'use strict';
const { createRequire } = require('node:module');
const { readClockPair, clockShiftMs, clockCorrected } = require('./queries');

// ── Module-level state ────────────────────────────────────────────────────────
let _gen              = 0;    // incremented on cancel; invalidates pending async calls
let _owner            = null; // inject node holding the task
let _task             = null; // CronosTask in use
let _poll             = null; // setInterval handle (60 s clock check + zone re-read + write retry)
let _zone             = null; // timezone string in use (null = process zone)
let _wantedZone       = null; // timezone last read from app_settings.gateway_timezone
let _firstAt          = null; // Date of first new-zone fire (zone-change flag comparison)
let _last             = null; // Date of most recent scheduled instant (F1 fallback base)
let _justFired        = false;// set in fire callback, consumed once in computeNextDate
let _writeRetry       = null; // { zone, firstAt } pending daily_irrigation_tick write
let _armingGeneration = -1;   // which gen is currently arming (-1 = none)
let _armFailed        = false;// the current failed arm has logged its error
let _flushRow         = null; // writes the pending row for the current owner
let _polling          = false;// prevent overlapping poll ticks
let _RED              = null; // cached RED runtime reference
let _clock            = null; // wall time and uptime at ownership or the last correction
let _rearm            = false;// arm again in the settings in use, without reading them
let _ranFor           = null; // ms of the latest 06:00 a check was sent for
let _madeUpFor        = null; // ms of the 06:00 whose make-up check was used
let _saveFailedAt     = null; // uptime when a watering of that check could not be saved
let _clockGainMs      = 0;    // how far the clock was moved forward since the last check

const ARM_READ_RETRIES = 12;   // with the wait below: 60 s of retries at boot
const ARM_READ_WAIT_MS = 5000;

// ── Helpers ───────────────────────────────────────────────────────────────────

function getREDLib() {
  if (_RED) return _RED;
  for (const k of Object.keys(require.cache)) {
    if (k.endsWith('/node-red/lib/red.js')) { _RED = require.cache[k].exports; return _RED; }
  }
  return null;
}

function getCronosjs() {
  for (const k of Object.keys(require.cache)) {
    if (k.endsWith('/@node-red/nodes/core/common/20-inject.js')) {
      return createRequire(k)('cronosjs');
    }
  }
  return null;
}

function next0600(zone, from) {
  const cronos = getCronosjs();
  if (!cronos) throw new Error('cronosjs not in require.cache');
  const { CronosExpression } = cronos;
  return CronosExpression.parse('0 6 * * *', zone ? { timezone: zone } : {}).nextDate(from);
}

function validFuture(d, nowMs) {
  return d instanceof Date && Number.isFinite(d.getTime()) && d.getTime() > nowMs;
}

function cancel() {
  _gen++;
  if (_task) { try { _task.stop(); } catch (_e) { void _e; } _task = null; }
  if (_poll) { clearInterval(_poll); _poll = null; }
  _owner        = null;
  _zone         = null;
  _wantedZone   = null;
  _firstAt      = null;
  _last         = null;
  _justFired    = false;
  _writeRetry   = null;
  _armFailed    = false;
  _flushRow     = null;
  _rearm        = false;
  _ranFor       = null;
  _madeUpFor    = null;
  _saveFailedAt = null;
  _clockGainMs  = 0;
  // _armingGeneration is intentionally not reset here; the gen increment makes
  // any in-flight armAsync stale and the finally guard handles cleanup.
}

// ── computeNextDate (called by cronosjs inside the timer pass, must not throw) ─

function computeNextDate(now) {
  try {
    const nowMs = now instanceof Date ? now.getTime() : Number(now);

    const fired = _justFired;
    _justFired = false;

    // Zone change-over: adopt new zone on the fire after a zone edit
    if (fired && _wantedZone !== _zone) {
      _zone = _wantedZone;
      // Write the row now, outside this timer pass; the poll retries a failure.
      if (_flushRow) setImmediate(_flushRow);
      let firstAt = null;
      try { firstAt = next0600(_zone, now); } catch (_e) { void _e; }
      if (firstAt && validFuture(firstAt, nowMs)) {
        _firstAt = firstAt;
        _last    = _firstAt;
        _writeRetry = { zone: _zone, firstAt: _firstAt };
        return _firstAt;
      }
      // Could not compute a valid firstAt in the new zone — fall through to primary.
      // The plan says stored firstAt is never returned; clear the stale value.
      _firstAt    = null;
      _writeRetry = { zone: _zone, firstAt: null };
    }

    // Primary: next 06:00 in _zone
    let primary = null;
    try { primary = next0600(_zone, now); } catch (_e) { void _e; }
    if (primary && validFuture(primary, nowMs)) { _last = primary; return primary; }

    // Fallback 1: last + ceil((now − last) / 24 h) × 24 h
    if (_last && Number.isFinite(_last.getTime())) {
      const diff = nowMs - _last.getTime();
      if (diff > 0) {
        const steps = Math.floor(diff / 86400000) + 1;
        let f1 = null;
        try { f1 = new Date(_last.getTime() + steps * 86400000); } catch (_e) { void _e; }
        if (f1 && validFuture(f1, nowMs)) { _last = f1; return f1; }
      }
    }

    // Fallback 2: now + 24 h (always finite; assumption about the pinned runtime)
    const f2 = new Date(nowMs + 86400000);
    _last = f2;
    return f2;
  } catch (e) {
    // Last-resort backstop — must not throw into the cronosjs pass
    try { return new Date(Date.now() + 86400000); } catch (_e) { return null; }
  }
}

// ── DB row helpers ─────────────────────────────────────────────────────────────

async function tryWriteTickRow(db, zone, firstAt) {
  if (!db) return false;
  try {
    const v = JSON.stringify({ v: 1, zone: zone || null, firstAt: firstAt ? firstAt.toISOString() : null });
    await db.run(
      "INSERT INTO app_settings (key, value) VALUES ('daily_irrigation_tick', ?) " +
      "ON CONFLICT(key) DO UPDATE SET value=excluded.value",
      [v]
    );
    return true;
  } catch (_e) { return false; }
}

// One write at a time per owner; a newer change-over during a write stays pending.
async function writePendingRow(dbRef) {
  const pending = _writeRetry;
  if (!pending || !dbRef.db || dbRef.writing) return;
  dbRef.writing = true;
  try {
    const ok = await tryWriteTickRow(dbRef.db, pending.zone, pending.firstAt);
    if (ok && _writeRetry === pending) _writeRetry = null;
  } finally {
    dbRef.writing = false;
  }
}

function acceptedZone(zone) {
  try {
    new Intl.DateTimeFormat('en', { timeZone: zone });
    return true;
  } catch (_e) { return false; }
}

// The stored row, or nulls when there is none. Throws while it is unreadable.
async function readStoredRow(db) {
  if (!db) throw new Error('osi-db-helper unavailable');
  const row = await db.get("SELECT value FROM app_settings WHERE key='daily_irrigation_tick'");
  const stored = { zone: null, firstAt: null };
  if (!row || typeof row.value !== 'string') return stored;
  try {
    const parsed = JSON.parse(row.value);
    if (parsed && parsed.v === 1) {
      if (typeof parsed.zone === 'string' && acceptedZone(parsed.zone)) stored.zone = parsed.zone;
      const firstAt = parsed.firstAt ? new Date(parsed.firstAt) : null;
      if (firstAt && Number.isFinite(firstAt.getTime())) stored.firstAt = firstAt;
    }
  } catch (_e) { void _e; }
  return stored;
}

// The saved OSI zone. A read error or a rejected zone keeps the one in use.
async function readSavedZone(db, inUse) {
  try {
    const row = await db.get("SELECT value FROM app_settings WHERE key='gateway_timezone'");
    if (!row || typeof row.value !== 'string' || row.value.length === 0) return null;
    return acceptedZone(row.value) ? row.value : inUse;
  } catch (_e) { return inUse; }
}

// What the inject emits; B, the first new-zone check, carries the flag, once.
// The zone goes along: a changed one is adopted before the queries are back.
function runMessage(tsMs) {
  _ranFor       = tsMs;
  _saveFailedAt = null;
  _clockGainMs  = 0;
  const first = _firstAt instanceof Date && tsMs === _firstAt.getTime();
  if (first) _firstAt = null;
  return first
    ? { payload: null, _checkZone: _zone, _zoneChangeCheck: true }
    : { payload: null, _checkZone: _zone };
}

// One error per failed arm, not one per retry.
function armError(node, message) {
  if (_armFailed) return;
  _armFailed = true;
  node.error(message);
}

function acquireDb(osiLib) {
  try {
    const r = osiLib.require('osi-db-helper');
    if (r && r.ok && r.value && typeof r.value.Database === 'function') {
      return new r.value.Database();
    }
  } catch (_e) { void _e; }
  return null;
}

// ── Clock correction (#890) ───────────────────────────────────────────────────

// The check due at `droppedMs` is dropped without a catch-up, and times count
// from now on. Pending zone edits stay pending. If the dropped check was the
// first in a new zone, the next one takes its place.
function acceptCorrectedClock(node, droppedMs) {
  const shiftMs = Math.round(clockShiftMs(_clock));
  _clock = readClockPair();
  _clockGainMs += Math.max(0, shiftMs);
  node.warn('F-TZ-1: gateway clock corrected by ' + shiftMs / 1000 + ' s, next check moves to the next 06:00');
  if (!(_firstAt instanceof Date) || _firstAt.getTime() !== droppedMs) return;
  let next = null;
  try { next = next0600(_zone, new Date(_clock.wallMs)); } catch (_e) { void _e; }
  if (!next || !validFuture(next, _clock.wallMs) || next.getTime() === droppedMs) return;
  _firstAt    = next;
  _writeRetry = { zone: _zone, firstAt: next };
  if (_flushRow) setImmediate(_flushRow);
}

// ── Make-up check ─────────────────────────────────────────────────────────────

const MAKE_UP_UNTIL_MS  = 2 * 3600000;
const MAKE_UP_STEADY_MS = 30 * 60000;
const MAKE_UP_OPENED_MS = 21 * 3600000;

// Until 08:00 the check of 06:00 runs once more if it did not run since the
// start, or if one of its waterings could not be saved. First 30 steady
// minutes: the check takes the mean of the last hour. claimWatering leaves out
// a valve that was opened since 21 hours before, 09:00 the day before. That is
// after yesterday's check, and it still finds an opening that was stored while
// the clock was up to 21 hours behind. A larger correction moves it back more.
function makeUpCheck(injectNode, node) {
  const now = readClockPair();
  const due = next0600(_zone, new Date(now.wallMs - MAKE_UP_UNTIL_MS)).getTime();
  if (due > now.wallMs - 60000 || _madeUpFor === due) return;
  if (_ranFor >= due && _saveFailedAt === null) return;
  if (now.uptimeMs - Math.max(_clock.uptimeMs, _saveFailedAt) < MAKE_UP_STEADY_MS || clockCorrected(_clock)) return;
  _madeUpFor = due;
  const since = new Date(due - Math.max(MAKE_UP_OPENED_MS, _clockGainMs)).toISOString();
  node.warn('F-TZ-1: the check of ' + new Date(due).toISOString() + ' is made up now');
  injectNode.send({ ...runMessage(due), _makeUpSince: since });
}

// Replace the running task, or retry when that failed. Its old callback does
// nothing from here on. Without reads, armAsync runs to its end in this call.
// Never call this inside the timer pass shared with the other injects.
function rearm(injectNode, genAtStart, node, osiLib, dbRef) {
  const old = _task;
  _task  = null;
  _rearm = true;
  if (old) old.stop();
  armAsync(injectNode, genAtStart, node, osiLib, dbRef)
    .catch(e => armError(node, 'F-TZ-1: arm error: ' + (e && e.message || e)));
}

// ── armAsync ──────────────────────────────────────────────────────────────────

async function armAsync(injectNode, genAtStart, node, osiLib, dbRef) {
  // Single-flight: prevent concurrent arms for the same generation
  if (_armingGeneration === genAtStart) return;
  _armingGeneration = genAtStart;

  function guardOwner() {
    if (_gen !== genAtStart || _owner !== injectNode) return false;
    const RED = getREDLib();
    if (!RED) return false;
    if (RED.nodes.getNode(injectNode.id) !== injectNode) { cancel(); return false; }
    return true;
  }

  try {
    if (!guardOwner()) return;

    // Acquire CronosTask constructor
    let cronos = null;
    try { cronos = getCronosjs(); } catch (_e) { void _e; }
    if (!cronos || typeof cronos.CronosTask !== 'function') {
      armError(node, 'F-TZ-1: cronosjs not found in require.cache — no arm');
      return;
    }
    const { CronosTask } = cronos;
    if (!guardOwner()) return;

    // Read the row, retrying for 60 s; then arm in the process zone as main does.
    // After a clock correction the settings in use stay, and nothing is read.
    const rearming = _rearm;
    let stored = { zone: rearming ? _zone : null, firstAt: null };
    for (let attempt = 1; !rearming; attempt++) {
      if (!dbRef.db) dbRef.db = acquireDb(osiLib);
      try {
        stored = await readStoredRow(dbRef.db);
        break;
      } catch (e) {
        if (!guardOwner()) return;
        if (attempt === 1) {
          node.error('F-TZ-1: db read failed on arm — retrying for 60 s: ' + (e && e.message || e));
        }
        if (attempt > ARM_READ_RETRIES) break;
        await new Promise(resolve => setTimeout(resolve, ARM_READ_WAIT_MS));
        if (!guardOwner()) return;
      }
    }
    if (!guardOwner()) return;
    if (stored.firstAt) { _firstAt = stored.firstAt; _last = stored.firstAt; }

    // Read the saved zone too, so a run seconds after boot can change over.
    const wanted = rearming ? _wantedZone : dbRef.db ? await readSavedZone(dbRef.db, stored.zone) : stored.zone;
    if (!guardOwner()) return;

    _zone       = stored.zone;
    _wantedZone = wanted;

    // Compute target for late-run check relative to ownership time (not now)
    let targetMs = NaN;
    try {
      const tgt = next0600(_zone, new Date(_clock.wallMs));
      if (tgt instanceof Date) targetMs = tgt.getTime();
    } catch (_e) { void _e; }
    // Corrected during the reads: no late run for that target.
    if (clockCorrected(_clock)) { acceptCorrectedClock(node, targetMs); targetMs = NaN; }

    let lastRunMs;
    const task = new CronosTask({ nextDate: computeNextDate });
    // Drop a check found after a correction; arm again outside this call.
    // start() can run this callback itself, so the late run below goes too.
    const refuse = tsMs => {
      targetMs = NaN;
      acceptCorrectedClock(node, tsMs);
      setImmediate(() => { if (_task === task) rearm(injectNode, genAtStart, node, osiLib, dbRef); });
    };
    task.on('run', ts => {
      // Nothing may escape into the timer pass shared with the other injects.
      try {
        if (_gen !== genAtStart || _owner !== injectNode || _task !== task) return;
        const RED2 = getREDLib();
        if (!RED2 || RED2.nodes.getNode(injectNode.id) !== injectNode) { cancel(); return; }
        _justFired = true;
        // ts is a number (milliseconds) per cronosjs: this._emit('run', this._timestamp)
        const tsMs = typeof ts === 'number' ? ts : (ts instanceof Date ? ts.getTime() : NaN);
        if (clockCorrected(_clock)) { _justFired = false; refuse(tsMs); return; }
        lastRunMs = tsMs;
        injectNode.send(runMessage(tsMs));
      } catch (e) {
        _justFired = false;
        node.error('F-TZ-1: fire failed: ' + (e && e.message || e));
      }
    });

    let startConfirmed = false;
    _task = task;
    if (!guardOwner()) return;

    try {
      task.start();
      startConfirmed = true;
    } catch (e) {
      armError(node, 'F-TZ-1: task.start() threw: ' + (e && e.message || e));
    }

    if (!guardOwner()) return;
    // start() queues the task and then runs whatever is due on the shared timer,
    // so it can throw after registering. A queued task counts as armed; one that
    // never registered is dropped, and the poll retries.
    if (!task.isRunning) {
      _task = null;
      armError(node, 'F-TZ-1: task did not start — retrying');
      return;
    }
    _armFailed = false;
    _rearm = false;

    const nextCheck = task.nextRun;
    const nextCheckStr = nextCheck instanceof Date ? nextCheck.toISOString() : '(unknown)';
    // A sibling can throw after registration but before the timer is set.
    if (startConfirmed) node.log('F-TZ-1: armed, next check ' + nextCheckStr);

    // start() may already have fired 06:00 or queued it just before the clock
    // crossed 06:00. Catch up only if the boot read or retry missed it.
    if (Number.isFinite(targetMs) && targetMs <= Date.now() &&
        lastRunMs !== targetMs && nextCheck?.getTime() !== targetMs) {
      if (clockCorrected(_clock)) { refuse(targetMs); return; }
      try { injectNode.send(runMessage(targetMs)); }
      catch (e) { node.error('F-TZ-1: late run send failed: ' + (e && e.message || e)); }
    }

  } catch (e) {
    if (_gen === genAtStart) {
      // Keep a task that is already running; only one that never started is retried.
      if (_task && !_task.isRunning) _task = null;
      armError(node, 'F-TZ-1: arm error: ' + (e && e.message || e));
    }
  } finally {
    // Only reset if still our generation (prevents clearing a successor's flag)
    if (_armingGeneration === genAtStart) _armingGeneration = -1;
  }
}

// ── pollTick ──────────────────────────────────────────────────────────────────

async function pollTick(injectNode, genAtStart, node, osiLib, dbRef) {
  // Before the overlap guard, so a read that hangs cannot hide a correction or
  // hold up the retry of a failed re-arm. One attempt per tick; armAsync checks
  // the inject in the registry first.
  if (_gen === genAtStart && _owner === injectNode && (_task ? clockCorrected(_clock) : _rearm)) {
    if (_task) acceptCorrectedClock(node, _task.nextRun?.getTime());
    rearm(injectNode, genAtStart, node, osiLib, dbRef);
    if (!_task) return;
  }
  if (_polling) return;
  if (_gen !== genAtStart || _owner !== injectNode) return;

  _polling = true;
  try {
    const RED = getREDLib();
    if (!RED || RED.nodes.getNode(injectNode.id) !== injectNode) { cancel(); return; }

    // Re-acquire db helper if unavailable at arm time
    if (!dbRef.db) dbRef.db = acquireDb(osiLib);

    // Retry arm if no task running
    if (!_task) {
      await armAsync(injectNode, genAtStart, node, osiLib, dbRef);
      return;
    }

    // Re-read gateway_timezone to detect zone edits
    if (dbRef.db) {
      const wanted = await readSavedZone(dbRef.db, _wantedZone);
      if (_gen !== genAtStart) return;
      _wantedZone = wanted;
    }

    // Write pending tick row (zone change-over result)
    await writePendingRow(dbRef);

    if (_gen === genAtStart && _task) makeUpCheck(injectNode, node);

  } finally {
    _polling = false;
  }
}

// ── startArm (synchronous entry point called from the gate) ───────────────────

function startArm(msg, { node, osiLib } = {}) {
  const RED = getREDLib();
  if (!RED) {
    node.error('F-TZ-1: RED runtime not found — cannot arm');
    return;
  }

  // Find the inject node whose props.dailyTick value === msg.dailyTick (identity)
  let injectNode = null;
  RED.nodes.eachNode(cfg => {
    if (injectNode || cfg.type !== 'inject') return;
    const live = RED.nodes.getNode(cfg.id);
    if (!live || !Array.isArray(live.props)) return;
    const prop = live.props.find(p => p.p === 'dailyTick');
    if (prop && prop.v === msg.dailyTick) injectNode = live;
  });

  if (!injectNode) {
    node.error('F-TZ-1: inject not found by marker identity — no arm');
    return;
  }

  // A second marker from the current owner while arming or task running does nothing
  if (_owner === injectNode && (_task || _armingGeneration !== -1)) return;

  cancel();

  const genAtStart = ++_gen;
  _clock = readClockPair();
  _owner = injectNode;

  // Claim the cronjob slot BEFORE the first await (InjectNode.close calls stop())
  injectNode.cronjob = { stop: () => { if (_owner === injectNode) cancel(); } };

  // Load db helper (may be null; armAsync and pollTick will re-acquire)
  const dbRef = { db: acquireDb(osiLib), writing: false };
  _flushRow = () => writePendingRow(dbRef)
    .catch(e => node.error('F-TZ-1: row write error: ' + (e && e.message || e)));

  // Start poll interval (60 s clock check + zone re-read + write retry + arm retry)
  _poll = setInterval(() => {
    pollTick(injectNode, genAtStart, node, osiLib, dbRef)
      .catch(e => node.error('F-TZ-1: poll error: ' + (e && e.message || e)));
  }, 60000);

  // Kick off async arm (errors surfaced via node.error)
  armAsync(injectNode, genAtStart, node, osiLib, dbRef)
    .catch(e => armError(node, 'F-TZ-1: arm error: ' + (e && e.message || e)));
}

// ── Wrapped buildZonesQuery (the gate) ───────────────────────────────────────

const _origBuildZonesQuery = require('./queries').buildZonesQuery;

function buildZonesQuery(msg, ctx = {}) {
  // Absent field: existing path unchanged
  if (!('dailyTick' in msg)) return _origBuildZonesQuery(msg, ctx);

  const { node } = ctx;
  const isOwn = Object.prototype.hasOwnProperty.call(msg, 'dailyTick');
  const val    = msg.dailyTick;

  // Invalid marker: not own, or null, or not an object
  if (!isOwn || val === null || typeof val !== 'object') {
    if (node && typeof node.error === 'function') {
      node.error('F-TZ-1: invalid dailyTick marker (own=' + isOwn + ' type=' + typeof val + ')');
    }
    return null;
  }

  // Valid own non-null object: start arm, return null to suppress evaluation
  startArm(msg, ctx);
  return null;
}

// ── Wrapped decide (the claim) ───────────────────────────────────────────────

const { decide: _origDecide, bootClockStatus } = require('./decision');
const { pauseReason } = require('../osi-irrigation-policy/occurrences');
const { localParts } = require('../osi-valve-control/plan');
let _claims = Promise.resolve(); // the zones of one check claim one after the other
const _wateredAt = new Map(); // zone id -> process uptime of its last watering

function decide(msg, ctx = {}) {
  const checkZone = msg._checkZone === undefined ? _zone : msg._checkZone;
  const wateredMsAgo = readClockPair().uptimeMs - _wateredAt.get(msg.zone && msg.zone.zone_id);
  const out = _origDecide(msg, { ...ctx, checkZone, wateredMsAgo });
  if (!out || !out[0]) return out;
  // Each claim opens its own connection. Four that wait for the write lock hold
  // all worker threads of the driver, and the one that has the lock stands still.
  const claim = () => claimWatering(out, msg, ctx);
  return (_claims = _claims.then(claim, claim));
}

// The local date of a valve, as the page stores it with "Skip today".
function localDate(ms, timezone) {
  const p = localParts(new Date(ms), timezone);
  return [p.year, String(p.month).padStart(2, '0'), String(p.day).padStart(2, '0')].join('-');
}

// last_triggered_at is written, flushed to the disk, before the command leaves.
// No command if it cannot be written, or if it is no longer the value this
// decision was made on: then another check has watered. The schedule must still
// meet the conditions of the zones query. A make-up check also leaves out a
// zone whose valve was opened since msg._makeUpSince; 0 seconds is a closing.
// "Pause all schedules" and "Skip today" of this valve stop the watering, and
// a make-up check after "Resume" does not make it up: it runs within 2 hours of
// the 06:00 that recorded the pause.
async function claimWatering([command, event, update], msg, { node, osiLib, Date = globalThis.Date }) {
  const zone = msg.zone;
  const label = 'daily check: zone ' + zone.zone_id;
  const since = msg._makeUpSince;
  const now = Date.now();
  try {
    const helper = osiLib.require('osi-db-helper');
    if (!helper.ok) throw new Error(helper.error);
    const claimed = await helper.value.isolatedFarmingTransaction(async tx => {
      const row = await tx.get('SELECT s.last_triggered_at, vs.scheduler_status, vs.skip_today_date,' +
        " COALESCE(NULLIF(iz.timezone, ''), (SELECT value FROM app_settings WHERE key = 'gateway_timezone'), 'UTC') AS timezone" +
        ' FROM irrigation_schedules s JOIN irrigation_zones iz ON iz.id = s.irrigation_zone_id' +
        ' LEFT JOIN valve_settings vs ON UPPER(vs.device_eui) = UPPER(?)' +
        ' WHERE iz.id = ? AND s.enabled = 1 AND iz.deleted_at IS NULL' +
        (since ? ' AND NOT EXISTS (SELECT 1 FROM valve_actuation_expectations e WHERE UPPER(e.device_eui) = UPPER(?)' +
          ' AND e.commanded_duration_seconds <> 0 AND e.commanded_at >= ?)' +
          " AND NOT EXISTS (SELECT 1 FROM irrigation_events p WHERE p.irrigation_zone_id = iz.id" +
          " AND p.reason IN ('scheduler_paused', 'skip_today') AND p.created_at BETWEEN datetime(?) AND datetime(?))" : ''),
        since ? [zone.valve_deveui, zone.zone_id, zone.valve_deveui, since, new Date(now - 3 * 3600000).toISOString(), new Date(now).toISOString()] : [zone.valve_deveui, zone.zone_id]);
      if (!row || row.last_triggered_at !== zone.last_triggered_at) return false;
      const paused = pauseReason(row, row.scheduler_status === 'SKIP_TODAY' ? localDate(now, row.timezone) : null);
      if (paused) {
        const data = { ...command.payload.data, zone_id: zone.zone_id, valve_deveui: zone.valve_deveui, action: 'SKIP', reason: paused };
        await tx.run('INSERT INTO irrigation_events (user_id, irrigation_zone_id, action, reason, aggregate_kpa, threshold_kpa, duration_minutes, valve_deveui, payload_json)' +
          ' VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)', [zone.user_id, zone.zone_id, data.action, paused, data.mean_kpa_last_hour ?? null, data.threshold_kpa,
          data.duration_minutes, zone.valve_deveui, JSON.stringify(data)]);
        return paused;
      }
      await tx.run(update.topic);
      return true;
    });
    if (claimed !== true) {
      node.warn(label + (claimed ? ' not watered, valve ' + zone.valve_deveui + ': ' + claimed
        : ' not watered, another check has watered or the schedule was switched off' +
        (since ? ', or the valve was opened after ' + since + ', or the check was paused' : '')));
      return null;
    }
  } catch (e) {
    _saveFailedAt = readClockPair().uptimeMs;
    node.error(label + ' not watered, the watering could not be saved: ' + (e && e.message || e), msg);
    return null;
  }
  _wateredAt.set(zone.zone_id, readClockPair().uptimeMs);
  if (bootClockStatus(osiLib, Date).trusted !== true) {
    node.warn(label + ' waters by the saved time, time not confirmed by the internet');
  }
  return [command, event, null];
}

module.exports = {
  ...require('./queries'),
  ...require('./decision'),
  ...require('./schedule-save'),
  buildZonesQuery,
  decide,
};
