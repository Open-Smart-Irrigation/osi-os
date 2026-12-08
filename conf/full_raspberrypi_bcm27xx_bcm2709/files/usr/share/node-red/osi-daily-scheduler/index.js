'use strict';
const { createRequire } = require('node:module');

// ── Module-level state ────────────────────────────────────────────────────────
let _gen              = 0;    // incremented on cancel; invalidates pending async calls
let _owner            = null; // inject node holding the task
let _task             = null; // CronosTask in use
let _poll             = null; // setInterval handle (60 s zone re-read + write retry)
let _zone             = null; // timezone string in use (null = process zone)
let _wantedZone       = null; // timezone last read from app_settings.gateway_timezone
let _firstAt          = null; // Date of first new-zone fire (zone-change flag comparison)
let _last             = null; // Date of most recent scheduled instant (F1 fallback base)
let _justFired        = false;// set in fire callback, consumed once in computeNextDate
let _writeRetry       = null; // { zone, firstAt } pending daily_irrigation_tick write
let _armingGeneration = -1;   // which gen is currently arming (-1 = none)
let _polling          = false;// prevent overlapping poll ticks
let _RED              = null; // cached RED runtime reference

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

function acquireDb(osiLib) {
  try {
    const r = osiLib.require('osi-db-helper');
    if (r && r.ok && r.value && typeof r.value.Database === 'function') {
      return new r.value.Database();
    }
  } catch (_e) { void _e; }
  return null;
}

// ── armAsync ──────────────────────────────────────────────────────────────────

async function armAsync(injectNode, genAtStart, node, osiLib, dbRef, baseMsAtOwnership) {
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
      node.error('F-TZ-1: cronosjs not found in require.cache — no arm');
      return;
    }
    const { CronosTask } = cronos;
    if (!guardOwner()) return;

    // Re-acquire db if needed
    if (!dbRef.db) dbRef.db = acquireDb(osiLib);

    // Read daily_irrigation_tick row for boot zone and firstAt
    let savedZone = null;
    if (dbRef.db) {
      try {
        const row = await dbRef.db.get(
          "SELECT value FROM app_settings WHERE key='daily_irrigation_tick'"
        );
        if (!guardOwner()) return;
        if (row && typeof row.value === 'string') {
          try {
            const parsed = JSON.parse(row.value);
            if (parsed && parsed.v === 1) {
              if (typeof parsed.zone === 'string') {
                try {
                  new Intl.DateTimeFormat('en', { timeZone: parsed.zone });
                  savedZone = parsed.zone;
                } catch (_e) { void _e; }
              }
              if (parsed.firstAt) {
                try {
                  const fa = new Date(parsed.firstAt);
                  if (Number.isFinite(fa.getTime())) { _firstAt = fa; _last = fa; }
                } catch (_e) { void _e; }
              }
            }
          } catch (_e) { void _e; }
        }
      } catch (e) {
        node.error('F-TZ-1: db read failed on arm — retrying: ' + (e && e.message || e));
        if (!guardOwner()) return;
      }
    }

    _zone       = savedZone;
    _wantedZone = savedZone;

    if (!guardOwner()) return;

    // Compute target for late-run check relative to ownership time (not now)
    let targetMs = NaN;
    try {
      const tgt = next0600(_zone, new Date(baseMsAtOwnership));
      if (tgt instanceof Date) targetMs = tgt.getTime();
    } catch (_e) { void _e; }

    // Build the task with the fire callback
    const task = new CronosTask({ nextDate: computeNextDate });
    task.on('run', ts => {
      if (_gen !== genAtStart || _owner !== injectNode) return;
      const RED2 = getREDLib();
      if (!RED2 || RED2.nodes.getNode(injectNode.id) !== injectNode) { cancel(); return; }
      _justFired = true;
      // ts is a number (milliseconds) per cronosjs: this._emit('run', this._timestamp)
      const tsMs = typeof ts === 'number' ? ts : (ts instanceof Date ? ts.getTime() : NaN);
      const isFirstAt = _firstAt instanceof Date &&
                        Number.isFinite(tsMs) &&
                        tsMs === _firstAt.getTime();
      try {
        injectNode.send(isFirstAt ? { payload: null, _zoneChangeCheck: true } : { payload: null });
      } catch (e) {
        node.error('F-TZ-1: send failed: ' + (e && e.message || e));
        _justFired = false;
      }
    });

    _task = task;
    if (!guardOwner()) return;

    try {
      task.start();
    } catch (e) {
      // start() may throw after the task is added to the timer; treat as armed
      node.error('F-TZ-1: task.start() threw: ' + (e && e.message || e));
    }

    if (!guardOwner()) return;

    const nextCheck = task.nextRun;
    const nextCheckStr = nextCheck instanceof Date ? nextCheck.toISOString() : '(unknown)';
    node.log('F-TZ-1: armed, next check ' + nextCheckStr);

    // Late run: if the ownership-time 06:00 has passed during the boot read or retry
    if (Number.isFinite(targetMs) && targetMs <= Date.now()) {
      try { injectNode.send({ payload: null }); }
      catch (e) { node.error('F-TZ-1: late run send failed: ' + (e && e.message || e)); }
    }

  } finally {
    // Only reset if still our generation (prevents clearing a successor's flag)
    if (_armingGeneration === genAtStart) _armingGeneration = -1;
  }
}

// ── pollTick ──────────────────────────────────────────────────────────────────

async function pollTick(injectNode, genAtStart, node, osiLib, dbRef, baseMsAtOwnership) {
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
      await armAsync(injectNode, genAtStart, node, osiLib, dbRef, baseMsAtOwnership);
      return;
    }

    // Re-read gateway_timezone to detect zone edits
    if (dbRef.db) {
      try {
        const row = await dbRef.db.get(
          "SELECT value FROM app_settings WHERE key='gateway_timezone'"
        );
        if (_gen !== genAtStart) return;
        if (row && typeof row.value === 'string' && row.value.length > 0) {
          try {
            new Intl.DateTimeFormat('en', { timeZone: row.value });
            _wantedZone = row.value;
          } catch (_e) { void _e; }
        } else {
          _wantedZone = null;
        }
      } catch (_e) { void _e; }
    }

    // Write pending tick row (zone change-over result)
    if (_writeRetry && dbRef.db) {
      const { zone, firstAt } = _writeRetry;
      const ok = await tryWriteTickRow(dbRef.db, zone, firstAt);
      if (ok) _writeRetry = null;
    }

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

  const genAtStart        = ++_gen;
  const baseMsAtOwnership = Date.now();
  _owner = injectNode;

  // Claim the cronjob slot BEFORE the first await (InjectNode.close calls stop())
  injectNode.cronjob = { stop: () => { if (_owner === injectNode) cancel(); } };

  // Load db helper (may be null; armAsync and pollTick will re-acquire)
  const dbRef = { db: acquireDb(osiLib) };

  // Start poll interval (60 s zone re-read + write retry + arm retry)
  _poll = setInterval(() => {
    pollTick(injectNode, genAtStart, node, osiLib, dbRef, baseMsAtOwnership)
      .catch(e => node.error('F-TZ-1: poll error: ' + (e && e.message || e)));
  }, 60000);

  // Kick off async arm (errors surfaced via node.error)
  armAsync(injectNode, genAtStart, node, osiLib, dbRef, baseMsAtOwnership)
    .catch(e => node.error('F-TZ-1: arm error: ' + (e && e.message || e)));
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

module.exports = {
  ...require('./queries'),
  ...require('./decision'),
  ...require('./schedule-save'),
  buildZonesQuery,
};
