'use strict';
const { createRequire } = require('node:module');

// ── Module-level state ────────────────────────────────────────────────────────
let _gen        = 0;      // incremented on cancel; guards pending async calls
let _owner      = null;   // inject node that holds the task
let _task       = null;   // CronosTask in use
let _poll       = null;   // setInterval handle (60 s zone re-read)
let _zone       = null;   // timezone string in use (null = process zone)
let _wantedZone = null;   // timezone last read from gateway_timezone
let _firstAt    = null;   // Date of the first new-zone fire (zone-change flag)
let _last       = null;   // Date of most recent scheduled instant (F1 fallback base)
let _justFired  = false;  // set in fire callback, consumed once in computeNextDate
let _writeRetry = null;   // { zone, firstAt } pending daily_irrigation_tick write
let _arming     = false;  // prevent concurrent armAsync calls
let _polling    = false;  // prevent overlapping poll ticks
let _RED        = null;   // cached RED runtime reference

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
  _arming = false;
  if (_task) { try { _task.stop(); } catch (_e) { void _e; } _task = null; }
  if (_poll) { clearInterval(_poll); _poll = null; }
  _owner = null;
}

// ── computeNextDate (called by cronosjs inside the timer pass) ────────────────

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
      }
      _writeRetry = { zone: _zone, firstAt: _firstAt };
      if (_firstAt) return _firstAt;
      // No valid firstAt in new zone — fall through to primary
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

// ── armAsync ──────────────────────────────────────────────────────────────────

async function armAsync(injectNode, genAtStart, node, dbRef) {
  if (_arming) return;
  _arming = true;
  const baseMs = Date.now();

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
                  if (Number.isFinite(fa.getTime())) _firstAt = fa;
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

    // Compute target for late-run check (uses zone just determined, before task.start())
    let targetDate = null;
    try { targetDate = next0600(_zone, new Date(baseMs)); } catch (_e) { void _e; }

    // Build the task
    const task = new CronosTask({ nextDate: computeNextDate });
    task.on('run', ts => {
      if (_gen !== genAtStart || _owner !== injectNode) return;
      const RED2 = getREDLib();
      if (!RED2 || RED2.nodes.getNode(injectNode.id) !== injectNode) { cancel(); return; }
      _justFired = true;
      const isFirstAt = _firstAt instanceof Date &&
                        ts instanceof Date &&
                        ts.getTime() === _firstAt.getTime();
      try {
        injectNode.send(isFirstAt ? { payload: null, _zoneChangeCheck: true } : { payload: null });
      } catch (e) {
        node.error('F-TZ-1: send failed: ' + (e && e.message || e));
        _justFired = false;
      }
    });

    // Validate first nextDate before start()
    const testDate = computeNextDate(new Date());
    if (!testDate || !validFuture(testDate, Date.now())) {
      node.error('F-TZ-1: first nextDate invalid — will retry');
      _task = null;
      return;
    }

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

    // Late run: if 06:00 passed during the boot read, emit it now
    if (targetDate instanceof Date && targetDate.getTime() <= Date.now()) {
      try { injectNode.send({ payload: null }); }
      catch (e) { node.error('F-TZ-1: late run send failed: ' + (e && e.message || e)); }
    }

  } finally {
    _arming = false;
  }
}

// ── pollTick ──────────────────────────────────────────────────────────────────

async function pollTick(injectNode, genAtStart, node, osiLib, dbRef) {
  if (_polling) return;
  if (_gen !== genAtStart || _owner !== injectNode) return;

  // Re-acquire db helper if unavailable at arm time
  if (!dbRef.db) {
    try {
      const r = osiLib.require('osi-db-helper');
      if (r && r.ok !== false && typeof r.Database === 'function') {
        dbRef.db = new r.Database();
      }
    } catch (_e) { void _e; }
  }

  _polling = true;
  try {
    const RED = getREDLib();
    if (!RED || RED.nodes.getNode(injectNode.id) !== injectNode) { cancel(); return; }

    // Retry arm if no task running
    if (!_task) {
      await armAsync(injectNode, genAtStart, node, dbRef);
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

  // A second marker from the current owner while a task is running does nothing
  if (_owner === injectNode && _task) return;

  cancel();

  const genAtStart = ++_gen;
  _owner = injectNode;

  // Claim the cronjob slot BEFORE the first await (InjectNode.close calls stop())
  injectNode.cronjob = { stop: () => { if (_owner === injectNode) cancel(); } };

  // Load db helper
  const dbRef = { db: null };
  try {
    const r = osiLib.require('osi-db-helper');
    if (r && r.ok !== false && typeof r.Database === 'function') {
      dbRef.db = new r.Database();
    }
  } catch (_e) { void _e; }

  // Start poll interval (60 s zone re-read + write retry)
  _poll = setInterval(() => {
    pollTick(injectNode, genAtStart, node, osiLib, dbRef)
      .catch(e => node.error('F-TZ-1: poll error: ' + (e && e.message || e)));
  }, 60000);

  // Kick off async arm (errors surfaced via node.error)
  armAsync(injectNode, genAtStart, node, dbRef)
    .catch(e => node.error('F-TZ-1: arm error: ' + (e && e.message || e)));
}

// ── Wrapped buildZonesQuery (the gate) ───────────────────────────────────────

const _origModule = {
  ...require('./queries'),
  ...require('./decision'),
  ...require('./schedule-save'),
};
const _origBuildZonesQuery = _origModule.buildZonesQuery;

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
