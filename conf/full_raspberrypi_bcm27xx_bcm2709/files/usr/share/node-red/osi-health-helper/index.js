'use strict';

const crypto = require('node:crypto');
const fs = require('node:fs');
const childProcess = require('node:child_process');
const { performance } = require('node:perf_hooks');

// Crash-loop escalation (refactor-program item 1.A4).
//
// procd respawns Node-RED indefinitely (`respawn 3600 5 -1`), so a crash-looping
// gateway still emits heartbeats between crashes and looks alive. This tracks a
// persistent local counter of "did Node-RED just (re)start soon after its last
// start" across process restarts, so the counter survives the very crashes it is
// counting. State lives in a plain JSON file (BusyBox ash has no better option).
const DEFAULT_CRASH_FILE_PATH = '/data/node-red-crash-count';
const CRASH_WINDOW_SECONDS = 300;
const CRASH_LOOP_THRESHOLD = 3;

function allNullHealth() {
  return {
    schema_sig: null,
    sync_linked: null,
    sync_pending: null,
    sync_oldest_age_s: null,
    sync_rejected: null,
    sync_rejected_recent: null,
    sync_dirty_pending: null,
    sync_dirty_rejected: null,
    command_ack_dead_lettered: null,
    disk_free_pct: null,
    crash_count: null,
    crash_looping: null,
    health_state: null,
    rtc_present: null,
    clock_source: null
  };
}

function crashFilePath(options) {
  return (options && options.crashFilePath) || DEFAULT_CRASH_FILE_PATH;
}

function crashWindowMs(options) {
  const seconds = Number(options && options.crashWindowSeconds);
  return (Number.isFinite(seconds) && seconds > 0 ? seconds : CRASH_WINDOW_SECONDS) * 1000;
}

function crashLoopThreshold(options) {
  const value = Number(options && options.crashLoopThreshold);
  return Number.isFinite(value) && value > 0 ? value : CRASH_LOOP_THRESHOLD;
}

// Reads the crash-count file. Never throws: a missing file, unreadable file, or
// corrupt JSON payload is treated identically to "no crash history yet" so a
// damaged file cannot itself brick health reporting or startup registration.
function readCrashFile(options) {
  const filePath = crashFilePath(options);
  try {
    const raw = fs.readFileSync(filePath, 'utf8');
    const parsed = JSON.parse(raw);
    const count = Number(parsed && parsed.count);
    const lastCrashAt = Number(parsed && parsed.lastCrashAt);
    const startedAt = Number(parsed && parsed.startedAt);
    return {
      count: Number.isFinite(count) && count >= 0 ? count : 0,
      lastCrashAt: Number.isFinite(lastCrashAt) ? lastCrashAt : null,
      startedAt: Number.isFinite(startedAt) ? startedAt : null
    };
  } catch (_) {
    return { count: 0, lastCrashAt: null, startedAt: null };
  }
}

function writeCrashFile(options, state) {
  const target = crashFilePath(options);
  const tmp = target + '.tmp';
  fs.writeFileSync(tmp, JSON.stringify(state), 'utf8');
  fs.renameSync(tmp, target);
}

// Read-only view of the current crash state; safe to call on every health
// gather (does not mutate the file or count this call as a startup).
function readCrashState(options) {
  const state = readCrashFile(options);
  const overThreshold = state.count >= crashLoopThreshold(options);
  const stableMs = state.startedAt !== null ? Date.now() - state.startedAt : 0;
  const looping = overThreshold && stableMs >= 0 && stableMs < crashWindowMs(options);
  return {
    crash_count: state.count,
    crash_looping: looping
  };
}

// Call once per Node-RED process startup. If the previous recorded start
// happened within CRASH_WINDOW_SECONDS, this start is treated as another
// crash-loop respawn and the counter increments; otherwise the counter resets
// to 0 (a fresh, healthy start). Always writes the file back with the new
// state so the next startup has something to compare against.
function registerStartup(options) {
  const existing = readCrashFile(options);
  const now = Date.now();
  const delta = now - existing.lastCrashAt;
  const withinWindow = existing.lastCrashAt !== null && delta >= 0 && delta < crashWindowMs(options);
  const count = withinWindow ? existing.count + 1 : 0;

  try {
    writeCrashFile(options, { count, lastCrashAt: now, startedAt: now });
  } catch (_) {}

  return {
    crash_count: count,
    crash_looping: count >= crashLoopThreshold(options)
  };
}

function quoteIdentifier(identifier) {
  return '"' + String(identifier).replace(/"/g, '""') + '"';
}

async function queryAll(db, sql) {
  if (!db || typeof db.all !== 'function') throw new Error('database facade missing all()');
  return await db.all(sql);
}

async function queryGet(db, sql) {
  if (db && typeof db.get === 'function') return await db.get(sql);
  const rows = await queryAll(db, sql);
  return rows && rows[0];
}

function toCount(row) {
  return Number(row && row.c != null ? row.c : 0);
}

function compareByCodepoint(left, right) {
  const a = String(left);
  const b = String(right);
  if (a < b) return -1;
  if (a > b) return 1;
  return 0;
}

async function structuralSignature(db) {
  const tables = await queryAll(
    db,
    "SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%' ORDER BY name"
  );
  const projectedTables = [];

  for (const table of tables) {
    const tableName = table.name;
    const columns = (await queryAll(db, `PRAGMA table_info(${quoteIdentifier(tableName)})`))
      .sort((left, right) => Number(left.cid) - Number(right.cid))
      .map((column) => ({
        name: column.name,
        type: column.type,
        notnull: Number(column.notnull),
        dflt_value: column.dflt_value == null ? null : String(column.dflt_value),
        pk: Number(column.pk)
      }));

    const indexRows = (await queryAll(db, `PRAGMA index_list(${quoteIdentifier(tableName)})`))
      .slice()
      .sort((left, right) => compareByCodepoint(left.name, right.name));
    const indexes = [];
    for (const index of indexRows) {
      const indexName = index.name;
      const indexColumns = (await queryAll(db, `PRAGMA index_info(${quoteIdentifier(indexName)})`))
        .sort((left, right) => Number(left.seqno) - Number(right.seqno))
        .map((column) => ({
          seqno: Number(column.seqno),
          name: column.name
        }));
      indexes.push({
        name: indexName,
        unique: Number(index.unique),
        partial: Number(index.partial || 0),
        columns: indexColumns
      });
    }

    projectedTables.push({ name: tableName, columns, indexes });
  }

  const triggers = (await queryAll(
    db,
    "SELECT name FROM sqlite_master WHERE type='trigger' ORDER BY name"
  )).map((trigger) => ({
    name: trigger.name
  }));

  const input = JSON.stringify({ version: 1, tables: projectedTables, triggers });
  return crypto.createHash('sha256').update(Buffer.from(input, 'utf8')).digest('hex').slice(0, 16);
}

function roundedFreePct(available, total) {
  const free = Number(available);
  const blocks = Number(total);
  if (!Number.isFinite(free) || !Number.isFinite(blocks) || blocks <= 0) {
    throw new Error('invalid disk free values');
  }
  return Math.max(0, Math.min(100, Math.round((free / blocks) * 100)));
}

function boundedTimeoutMs(timeoutMs) {
  const value = Number(timeoutMs);
  return Number.isFinite(value) && value > 0 ? Math.ceil(value) : 4000;
}

function dfDiskFreePct(diskPath, timeoutMs) {
  return new Promise((resolve, reject) => {
    childProcess.execFile(
      'df',
      ['-kP', diskPath],
      { encoding: 'utf8', timeout: boundedTimeoutMs(timeoutMs), maxBuffer: 16 * 1024 },
      (error, stdout) => {
        if (error) {
          reject(error);
          return;
        }
        try {
          const lines = String(stdout || '').trim().split(/\r?\n/).filter(Boolean);
          if (lines.length < 2) throw new Error('df output missing data row');
          const columns = lines[1].trim().split(/\s+/);
          const total = Number(columns[1]);
          const available = Number(columns[3]);
          resolve(roundedFreePct(available, total));
        } catch (parseError) {
          reject(parseError);
        }
      }
    );
  });
}

async function diskFreePct(diskPath, timeoutMs) {
  try {
    if (typeof fs.statfsSync === 'function') {
      const stats = fs.statfsSync(diskPath);
      return roundedFreePct(stats.bavail, stats.blocks);
    }
  } catch (_) {}

  return await dfDiskFreePct(diskPath, timeoutMs);
}

// 2024-01-01T00:00:00Z — same plausibility floor as clampRecordedAt (5.6).
const RTC_EPOCH_FLOOR = 1704067200;

function rtcHealth({ rtcSysfsPath = '/sys/class/rtc/rtc0', hwclockRunner } = {}) {
  const nodePath = require('node:path');
  try {
    if (rtcSysfsPath && fs.existsSync(rtcSysfsPath)) {
      const epochPath = nodePath.join(rtcSysfsPath, 'since_epoch');
      let raw;
      try {
        raw = fs.readFileSync(epochPath, 'utf8').trim();
      } catch (readErr) {
        // ENOENT → since_epoch file missing; fall through to hwclock / absent.
        // Any other error (EACCES, EIO) → RTC device exists but unreadable.
        if (readErr && readErr.code !== 'ENOENT') {
          return { rtc_present: null, clock_source: null };
        }
        raw = null;
      }
      if (raw !== null) {
        const epoch = Number(raw);
        if (Number.isFinite(epoch) && epoch > RTC_EPOCH_FLOOR) {
          // Plausible epoch — check hctosys to confirm system clock came from RTC.
          const hctosysPath = nodePath.join(rtcSysfsPath, 'hctosys');
          let hctosys = null;
          try {
            hctosys = fs.readFileSync(hctosysPath, 'utf8').trim();
          } catch (_) {}
          if (hctosys === '1') {
            return { rtc_present: true, clock_source: 'rtc' };
          }
          return { rtc_present: true, clock_source: null };
        }
        if (Number.isFinite(epoch) && epoch > 0) {
          // RTC hardware present but epoch is implausible (before 2024).
          return { rtc_present: true, clock_source: null };
        }
        // epoch <= 0 or NaN with readable file — RTC present but clock not useful.
        return { rtc_present: true, clock_source: null };
      }
    }
    if (typeof hwclockRunner === 'function') {
      try { hwclockRunner(); return { rtc_present: true, clock_source: 'rtc' }; }
      catch (_) { return { rtc_present: false, clock_source: null }; }
    }
    if (rtcSysfsPath) return { rtc_present: false, clock_source: null };
    return { rtc_present: null, clock_source: null };
  } catch (_) {
    return { rtc_present: null, clock_source: null };
  }
}

async function gatherWork(db, diskPath, timeoutMs, options) {
  const health = allNullHealth();

  try {
    health.schema_sig = await structuralSignature(db);
  } catch (_) {}

  try {
    const row = await queryGet(db, "SELECT linked FROM sync_link_state WHERE peer_node='cloud'");
    health.sync_linked = !!(row && row.linked);
  } catch (_) {}

  try {
    health.sync_pending = toCount(await queryGet(
      db,
      'SELECT COUNT(*) c FROM sync_outbox WHERE delivered_at IS NULL AND rejected_at IS NULL'
    ));
  } catch (_) {}

  try {
    health.sync_rejected = toCount(await queryGet(
      db,
      'SELECT COUNT(*) c FROM sync_outbox WHERE rejected_at IS NOT NULL'
    ));
  } catch (_) {}

  // sync_rejected is all-time and terminal (nothing ever clears rejected_at),
  // so on a gateway with real history it never returns to zero on its own and
  // would permanently fail a canary built on it. sync_rejected_recent is the
  // windowed counterpart the health_state derivation below actually uses.
  // rejected_at is an ISO-8601 string with 'T' and 'Z'; the cutoff must use
  // the same format, or a text comparison against datetime()'s space form
  // counts every row on the cutoff's date and the window reaches 48 hours.
  try {
    health.sync_rejected_recent = toCount(await queryGet(
      db,
      "SELECT COUNT(*) c FROM sync_outbox WHERE rejected_at IS NOT NULL AND rejected_at >= strftime('%Y-%m-%dT%H:%M:%fZ','now','-24 hours')"
    ));
  } catch (_) {}

  try {
    health.sync_dirty_pending = toCount(await queryGet(
      db,
      "SELECT COUNT(*) c FROM sync_history_dirty_keys WHERE status='pending'"
    ));
  } catch (_) {}

  // A history key the cloud rejected three times leaves 'pending' for good
  // (only a change to its row re-queues it), so sync_dirty_pending stops
  // showing it. Counted apart, and kept out of health_state: like the
  // all-time sync_rejected it does not return to zero on its own.
  try {
    health.sync_dirty_rejected = toCount(await queryGet(
      db,
      "SELECT COUNT(*) c FROM sync_history_dirty_keys WHERE status='rejected'"
    ));
  } catch (_) {}

  // A command ACK the cloud never accepted and that will not be sent again:
  // command-ack-mark-delivered and command-ack-build-batch mark such a row
  // delivered with a 'dead_letter:' reason. The cloud then shows the command
  // as expired or failed, whatever ran on the edge. Delivered rows are pruned
  // after their retention, so this is a recent count. Kept out of
  // health_state: it does not return to zero on its own.
  try {
    health.command_ack_dead_lettered = toCount(await queryGet(
      db,
      "SELECT COUNT(*) c FROM command_ack_outbox WHERE delivered_at IS NOT NULL AND last_error LIKE 'dead_letter:%'"
    ));
  } catch (_) {}

  try {
    const row = await queryGet(
      db,
      "SELECT COUNT(*) c, CAST((julianday('now') - julianday(MIN(occurred_at))) * 86400 AS INTEGER) s " +
        'FROM sync_outbox WHERE delivered_at IS NULL AND rejected_at IS NULL'
    );
    const pending = toCount(row);
    const rawOldest = row ? row.s : 0;
    health.sync_oldest_age_s = pending > 0 && (rawOldest === null || rawOldest === undefined)
      ? Number.MAX_SAFE_INTEGER
      : Math.max(0, Number(rawOldest || 0));
  } catch (_) {}

  try {
    health.disk_free_pct = await diskFreePct(diskPath, timeoutMs);
  } catch (_) {}

  try {
    const crashState = readCrashState(options);
    health.crash_count = crashState.crash_count;
    health.crash_looping = crashState.crash_looping;
  } catch (_) {}

  try {
    const rtc = rtcHealth({
      rtcSysfsPath: options && options.rtcSysfsPath,
      hwclockRunner: options && options.hwclockRunner
    });
    health.rtc_present = rtc.rtc_present;
    health.clock_source = rtc.clock_source;
  } catch (_) {}

  try {
    const errorCount = Number(options && options.errorCount);
    const hasErrors = Number.isFinite(errorCount) && errorCount > 0;
    const syncRejectedRecent = Number(health.sync_rejected_recent);
    const hasRejected = Number.isFinite(syncRejectedRecent) && syncRejectedRecent > 0;
    health.health_state = health.crash_looping
      ? 'crash_looping'
      : (hasErrors || hasRejected ? 'degraded' : 'healthy');
  } catch (_) {}

  // A payload a cut deploy switched in runs unverified until the next deploy
  // checks it, or is held stopped: say so where the health answer goes.
  const payloadState = readPayloadState(options);
  if (payloadState && !health.crash_looping) health.health_state = payloadState;

  return health;
}

// "unverified" or "held" from /srv/node-red/payload-state.json (written by
// deploy.sh and node-red.init through the payload swap helper), or null.
function readPayloadState(options = {}) {
  const file = (options && options.payloadStatePath) || '/srv/node-red/payload-state.json';
  try {
    const record = JSON.parse(fs.readFileSync(file, 'utf8'));
    if (record && record.format === 1 && (record.state === 'unverified' || record.state === 'held')) return record.state;
  } catch (_) {
    // No state file, or one this helper does not understand: nothing to report.
  }
  return null;
}

function gatherEdgeHealth(db, options = {}) {
  const timeoutMs = Number.isFinite(Number(options.timeoutMs)) && Number(options.timeoutMs) > 0
    ? Number(options.timeoutMs)
    : 4000;
  const diskPath = options.diskPath || '/data';

  return new Promise((resolve) => {
    let settled = false;
    const finish = (value) => {
      if (settled) return;
      settled = true;
      resolve(value);
    };
    const timer = setTimeout(() => finish(allNullHealth()), timeoutMs);

    Promise.resolve()
      .then(() => gatherWork(db, diskPath, timeoutMs, options))
      .then(
        (health) => {
          clearTimeout(timer);
          finish(health);
        },
        () => {
          clearTimeout(timer);
          finish(allNullHealth());
        }
      );
  });
}

// Record Error (issue #462). A request that a token guard rejected with 401
// is a client mistake, not a gateway fault. It must not raise
// error_counts.total: that counter keeps health_state at 'degraded' until
// Node-RED restarts, and the cloud and the deploy canary gate read it as
// errors_total. A guard marks its rejection by setting msg._osiAuthFailure
// on the message it throws on, and Node-RED keeps that tag on the copy each
// catch node receives. An untagged error with the same text, such as a 401
// in the cloud sync flows, still counts. Rejections stay visible through the
// rate-limited warning.
const AUTH_REJECTION_CODES = new Set(['MISSING_BEARER', 'INVALID_TOKEN', 'TOKEN_EXPIRED']);
const RECORD_ERROR_WARN_INTERVAL_MS = 60000;

function isAuthRejection(msg) {
  const tag = msg && msg._osiAuthFailure;
  if (!tag || typeof tag !== 'object') return false;
  if (Object.keys(tag).sort().join(',') !== 'code,format,sourceId') return false;
  const sourceId = msg.error && msg.error.source && msg.error.source.id;
  return tag.format === 1
    && AUTH_REJECTION_CODES.has(tag.code)
    && typeof sourceId === 'string'
    && sourceId !== ''
    && tag.sourceId === sourceId;
}

function recordError(msg, state = {}) {
  const m = msg || {};
  const now = Number.isFinite(state.now) ? state.now : Date.now();
  const err = m.error || m._error || {};
  const source = err.source || (m._error && m._error.source) || {};
  const rawMessage = err.message || (m.payload && m.payload.message) || String(err || 'unknown error');
  const message = String(rawMessage || 'unknown error').slice(0, 120);
  const src = String(source.name || source.id || source.type || m.topic || 'unknown');

  const counts = state.counts && typeof state.counts === 'object' ? state.counts : {};
  if (!isAuthRejection(m)) {
    const previousTotal = Number(counts.total || 0);
    counts.total = Number.isFinite(previousTotal) ? previousTotal + 1 : 1;
    counts.last = { at: now, src, message };
  }

  const warned = state.warned && typeof state.warned === 'object' ? state.warned : {};
  for (const key of Object.keys(warned)) {
    if (now - Number(warned[key] || 0) > RECORD_ERROR_WARN_INTERVAL_MS * 10) {
      delete warned[key];
    }
  }
  let warning = null;
  const lastWarned = Number(warned[message] || 0);
  if (!lastWarned || now - lastWarned >= RECORD_ERROR_WARN_INTERVAL_MS) {
    warned[message] = now;
    warning = src + ': ' + message;
  }
  return { counts, warned, warning };
}

// Gather Edge Health (inject every 60 s, once at start). A farm database
// state is published synchronously, before the first await, so the heartbeat
// built from the same tick carries it. Only when the driver could not be
// obtained (connections refused) is no connection attempted.
// A database fault replaces the gathered state. "checking" (the start-up
// check is still reading) and "not checked" (it could not run, or passed its
// bound) rank below degraded: they replace only healthy, so they never hide
// crash_looping or degraded.
const WEAK_DATABASE_STATES = new Set(['database_checking', 'database_not_checked']);
function withDatabaseState(gathered, databaseState) {
  if (!databaseState) return gathered;
  if (!WEAK_DATABASE_STATES.has(databaseState)) return databaseState;
  return gathered === 'healthy' || gathered == null ? databaseState : gathered;
}

// The last real gather and when it finished (monotonic ms). The heartbeat
// built from a tick reads the gather of the tick before, so the database
// state is laid over that sample; it is used while Build Heartbeat would
// still call it fresh.
const GATHERED_FRESH_MS = 180000;
let lastGathered = null;

// The state gatherWork gives from the crash file, the payload state of the
// deploy, the error count and the recent sync rejections, for a tick whose
// own gather has not finished. Same order as gatherWork: crash_looping, then
// held or unverified, then degraded, then healthy.
function baseState(crash, errorsTotal, sample, options) {
  if (crash.crash_looping) return 'crash_looping';
  const payloadState = readPayloadState(options);
  if (payloadState) return payloadState;
  const rejected = Number(sample && sample.sync_rejected_recent);
  return (Number.isFinite(errorsTotal) && errorsTotal > 0) || (Number.isFinite(rejected) && rejected > 0) ? 'degraded' : 'healthy';
}

async function refreshGlobal({ global, osiDb, options = {} }) {
  const errCounts = global.get('error_counts') || {};
  const errorsTotal = Number.isFinite(errCounts.total) ? errCounts.total : null;
  const errorsLastAt = errCounts.last && Number.isFinite(errCounts.last.at) ? errCounts.last.at : null;
  const meta = { at: Date.now(), errors_total: errorsTotal, errors_last_at: errorsLastAt };
  const database = osiDb.startupHealth();
  if (database.health_state) {
    // Published before the first await, so the heartbeat of this tick
    // carries it, over the last gathered figures (schema signature, sync
    // counters, disk) rather than in place of them. The crash state is
    // carried too: Build Heartbeat refills a null crash_count and then sets
    // health_state itself.
    const crash = readCrashState(options);
    const sample = lastGathered && performance.now() - lastGathered.at < GATHERED_FRESH_MS ? lastGathered.health : null;
    global.set('edge_health', Object.assign(allNullHealth(), sample || {}, meta, crash, {
      health_state: withDatabaseState(baseState(crash, errorsTotal, sample, options), database.health_state)
    }));
    // Only an unavailable driver refuses connections; a conflict is reported
    // and the gather goes on.
    if (database.driver_error) return null;
  }
  const _db = new osiDb.Database('/data/db/farming.db');
  try {
    const health = await gatherEdgeHealth(_db, Object.assign({}, options, { errorCount: errorsTotal }));
    // A gather that timed out answers all fields null; it is not a sample.
    if (health.crash_count != null || health.schema_sig != null) lastGathered = { health: Object.assign({}, health), at: performance.now() };
    if (database.health_state) {
      if (health.crash_count == null) Object.assign(health, readCrashState(options));
      health.health_state = withDatabaseState(health.health_state || baseState(health, errorsTotal, health, options), database.health_state);
    }
    global.set('edge_health', Object.assign(meta, health));
  } finally {
    _db.close(() => {});
  }
  return null;
}

// ---------------------------------------------------------------------------
// Fan and thermal control (0.9 fan fix). One implementation for Fan Control,
// System Stats, Build Heartbeat, Persist Gateway Health and the SET_FAN
// command. Every function takes the fs module as an argument so tests run
// against an in-memory sysfs; nothing here touches the real host.
//
// Pi 5 background: pwm1_enable of the pwm-fan driver only chooses how the PWM
// behaves at pwm1 == 0. It does not detach the fan from thermal_zone0. The
// step_wise governor sets the cooling level whenever one of its trip targets
// changes, so a speed written to pwm1 is overwritten at the next change (the
// live defect was a manual speed stepping down to 0 over a few cooling ticks).
// Holding a manual speed therefore means taking the governor out of the loop.
// The only way this module does that is policy "user_space": the zone stays
// enabled, so the kernel's critical trip still acts. thermal_zone0 mode
// "disabled" is never written, because a disabled zone runs no trips at all,
// the critical one included. A kernel without the user_space governor (the
// 6.6.86 images shipped before 0.9) refuses a manual speed; Auto and the
// telemetry keep working there.
//
// Handing the fan back is not just a policy write. The governor keeps its
// per-trip targets while it is out of the loop and writes the cooling device
// only when a target changes, so a stale target can leave pwm1 at whatever the
// manual speed was. Every hand-back therefore sets pwm1 itself first: 0 when
// the CPU is known to be below FAN_IDLE_C, otherwise FAN_SAFE_PWM. Auto while
// the kernel already controls the fan writes nothing.
// enforceThermalSafety() runs from the 60 s health tick. See
// docs/api/sync-endpoints.md, "Fan telemetry/control".
// ---------------------------------------------------------------------------
const HWMON_ROOT = '/sys/class/hwmon';
const THERMAL_ROOT = '/sys/class/thermal';
const RAW_PWM_CHIP = '/sys/class/pwm/pwmchip2';
const RAW_PWM_PERIOD = 41566;
// Active trip 4 of the Pi 5 device tree (75 C) is the top cooling level. A manual
// speed is refused at and above it, and the health tick takes it back there.
const FAN_RESTORE_C = 75;
// Trip 1 of the device tree is 50 C with 5 C hysteresis: below this the kernel
// holds the fan off by itself, so a hand-back may leave pwm1 at 0.
const FAN_IDLE_C = 45;
// Written to pwm1 when a hand-back cannot show the CPU is cool. Over-cooling is
// the safe error; the kernel takes over again at its next target change.
const FAN_SAFE_PWM = 255;

// forceRestore: the next health tick hands a manual zone back whatever the
// temperature. True at process start (a manual speed never outlives a Node-RED
// restart) and again after a hand-back that failed.
const thermalSafetyState = { forceRestore: true };

function resetThermalSafetyState() {
  thermalSafetyState.forceRestore = true;
}

function fanError(code, message, statusCode, cause) {
  const error = new Error(message);
  error.fanCode = code;
  error.statusCode = statusCode;
  if (cause) error.cause = cause;
  return error;
}

function errText(error) {
  return String(error && error.message ? error.message : error);
}

function isAbsence(error) {
  const code = error && error.code;
  return code === 'ENOENT' || code === 'ENOTDIR';
}

// A probe that reports through one warn(message) callback. quietAbsence keeps a
// gateway without the path (a Pi 4 has no pwmchip2) silent on every tick.
function warnProbe(warn, quietAbsence) {
  const say = typeof warn === 'function' ? warn : () => {};
  return {
    fail(probePath, error) {
      if (quietAbsence && isAbsence(error)) return;
      let what = 'probe of ' + probePath + ' failed';
      if (probePath === HWMON_ROOT) what = 'hwmon enumeration failed';
      else if (probePath === RAW_PWM_CHIP) what = 'pwmchip2 access check failed';
      else if (probePath.indexOf(HWMON_ROOT + '/') === 0) what = 'hwmon name read failed for ' + probePath.split('/')[4];
      say(what + ': ' + errText(error));
    }
  };
}

// {type:'hwmon'|'pwm', path} or null. probe is optional:
// {listed(dirs), ok(path), fail(path, error)}.
function findFanControl(fs, probe) {
  const p = probe || {};
  const ok = (path) => { if (typeof p.ok === 'function') p.ok(path); };
  const fail = (path, error) => { if (typeof p.fail === 'function') p.fail(path, error); };
  try {
    const dirs = fs.readdirSync(HWMON_ROOT);
    ok(HWMON_ROOT);
    if (typeof p.listed === 'function') p.listed(dirs);
    for (let i = 0; i < dirs.length; i++) {
      const namePath = HWMON_ROOT + '/' + dirs[i] + '/name';
      try {
        const name = String(fs.readFileSync(namePath, 'utf8')).trim();
        ok(namePath);
        if (name === 'pwmfan') return { type: 'hwmon', path: HWMON_ROOT + '/' + dirs[i] };
      } catch (e) {
        fail(namePath, e);
      }
    }
  } catch (e) {
    fail(HWMON_ROOT, e);
  }
  try {
    fs.accessSync(RAW_PWM_CHIP);
    ok(RAW_PWM_CHIP);
    return { type: 'pwm', path: RAW_PWM_CHIP };
  } catch (e) {
    fail(RAW_PWM_CHIP, e);
  }
  return null;
}

function readTrimmed(fs, file) {
  try {
    return String(fs.readFileSync(file, 'utf8')).trim();
  } catch (_) {
    return null;
  }
}

// 'auto' only when mode and policy both read back as the kernel's own control
// (mode enabled, a policy other than user_space). 'manual' when the zone is
// disabled or on user_space. Anything else, including a mode or policy that
// cannot be read, is 'unknown' and is treated as unsafe by the callers.
function zoneState(mode, policy) {
  if (!mode || !policy) return 'unknown';
  if (mode === 'disabled' || policy === 'user_space') return 'manual';
  if (mode === 'enabled' && policy !== null) return 'auto';
  return 'unknown';
}

// The thermal zone whose cooling device is the pwm-fan, with its current
// control state. Only a complete scan can establish an unbound fan.
function resolveThermalZone(fs) {
  let zones;
  try {
    zones = fs.readdirSync(THERMAL_ROOT);
  } catch (error) {
    return { state: 'unknown', lookupError: error };
  }
  let lookupError;
  for (const zoneName of zones) {
    if (!/^thermal_zone\d+$/.test(zoneName)) continue;
    const zonePath = THERMAL_ROOT + '/' + zoneName;
    let entries;
    try {
      entries = fs.readdirSync(zonePath);
    } catch (error) {
      lookupError = error;
      continue;
    }
    for (const entry of entries) {
      if (!/^cdev\d+$/.test(entry)) continue;
      const typePath = zonePath + '/' + entry + '/type';
      const type = readTrimmed(fs, typePath);
      if (!type) lookupError = new Error('cannot read ' + typePath);
      if (type !== 'pwm-fan') continue;
      const mode = readTrimmed(fs, zonePath + '/mode');
      const policy = readTrimmed(fs, zonePath + '/policy');
      const available = (readTrimmed(fs, zonePath + '/available_policies') || '').split(/\s+/).filter(Boolean);
      const state = zoneState(mode, policy);
      return {
        path: zonePath,
        mode,
        policy,
        availablePolicies: available,
        state,
        manual: state === 'manual'
      };
    }
  }
  return lookupError ? { state: 'unknown', lookupError } : null;
}

function readZoneTempC(fs, zone) {
  const raw = zone ? readTrimmed(fs, zone.path + '/temp') : null;
  const milli = raw === null ? NaN : Number(raw);
  return Number.isFinite(milli) ? milli / 1000 : null;
}

// What a hand-back must undo on a zone, kept by path so that a later lookup that
// finds nothing cannot cancel it: mode and policy as last known (null = unknown).
function restoreTarget(zone) {
  return { path: zone.path, mode: zone.mode, policy: zone.policy };
}

// Hand the zone at target.path back to the kernel: policy user_space (or
// unknown) -> step_wise, mode other than enabled -> enabled. Every write is
// attempted, then mode and policy are read back from the same path. Throws
// restore_failed on ANY failed write or when the readback does not affirm
// mode enabled and a policy that is not user_space.
function restoreThermalZone(fs, target) {
  const problems = [];
  if (target.policy === 'user_space' || target.policy === null) {
    try {
      fs.writeFileSync(target.path + '/policy', 'step_wise');
    } catch (e) {
      problems.push('policy: ' + errText(e));
    }
  }
  if (target.mode !== 'enabled') {
    try {
      fs.writeFileSync(target.path + '/mode', 'enabled');
    } catch (e) {
      problems.push('mode: ' + errText(e));
    }
  }
  const mode = readTrimmed(fs, target.path + '/mode');
  const policy = readTrimmed(fs, target.path + '/policy');
  if (mode !== 'enabled') problems.push('mode reads ' + (mode === null ? 'unreadable' : mode));
  if (policy === null) problems.push('policy reads unreadable');
  else if (policy === 'user_space') problems.push('policy still user_space');
  if (problems.length) {
    thermalSafetyState.forceRestore = true;
    throw fanError('restore_failed', 'kernel thermal control could not be restored (' + problems.join('; ') + ')', 500);
  }
}

// pwm1 first (best effort), then the zone. 0 only when the CPU is known to be
// below FAN_IDLE_C, otherwise FAN_SAFE_PWM: a stale governor target must not be
// able to leave a warm board at a manual speed or at zero. A pwm1 write that
// fails is returned, not thrown; a zone restore that fails throws.
function handBackToKernel(fs, ctrl, target, tempC) {
  let pwmError = null;
  if (ctrl && ctrl.type === 'hwmon') {
    const pwm = tempC !== null && tempC < FAN_IDLE_C ? '0' : String(FAN_SAFE_PWM);
    try {
      fs.writeFileSync(ctrl.path + '/pwm1', pwm);
      if (target.policy === 'user_space' && readTrimmed(fs, ctrl.path + '/pwm1') !== pwm) {
        pwmError = new Error('PWM hand-back could not be confirmed');
      }
    } catch (e) {
      pwmError = e;
    }
  }
  restoreThermalZone(fs, target);
  return { pwmError };
}

function readRawPwmValue(fs, ctrl) {
  const chan = ctrl.path + '/pwm3';
  const period = parseInt(String(fs.readFileSync(chan + '/period', 'utf8')).trim(), 10);
  const duty = parseInt(String(fs.readFileSync(chan + '/duty_cycle', 'utf8')).trim(), 10);
  return Math.round((1 - duty / period) * 255);
}

// What the gateway reports: {available, type, value, control}. value is the
// 0-255 PWM or null when it could not be read; control is 'auto' or 'manual'
// when a pwm-fan thermal zone is bound and its state is readable, and null when
// the kernel's thermal control cannot be observed (raw PWM, unbound fan,
// unreadable mode or policy).
function readFanState(fs, probe) {
  const ctrl = findFanControl(fs, probe);
  if (!ctrl) return { available: false, type: null, value: null, control: null };
  let value = null;
  try {
    value = ctrl.type === 'hwmon'
      ? parseInt(String(fs.readFileSync(ctrl.path + '/pwm1', 'utf8')).trim(), 10)
      : readRawPwmValue(fs, ctrl);
    if (!Number.isFinite(value)) value = null;
  } catch (_) {
    value = null;
  }
  let control = null;
  if (ctrl.type === 'hwmon') {
    const zone = resolveThermalZone(fs);
    if (zone && zone.state !== 'unknown') control = zone.state;
  }
  return { available: true, type: ctrl.type, value, control };
}

function applyRawPwm(fs, ctrl, speed, warn) {
  const chan = ctrl.path + '/pwm3';
  try { fs.accessSync(chan); } catch (e) { fs.writeFileSync(ctrl.path + '/export', '3'); }
  let curPeriod = 0;
  try {
    curPeriod = parseInt(String(fs.readFileSync(chan + '/period', 'utf8')).trim(), 10);
  } catch (e) {
    warn('PWM period read failed: ' + errText(e));
  }
  if (curPeriod !== RAW_PWM_PERIOD) {
    try {
      fs.writeFileSync(chan + '/enable', '0');
    } catch (e) {
      warn('PWM disable before period write failed: ' + errText(e));
    }
    fs.writeFileSync(chan + '/period', String(RAW_PWM_PERIOD));
  }
  fs.writeFileSync(chan + '/duty_cycle', String(Math.round((1 - speed / 255) * RAW_PWM_PERIOD)));
  fs.writeFileSync(chan + '/enable', '1');
}

// Set the fan to speed 0-255 (0 = Auto, the kernel controls the fan). Returns
// {speed, applied_pwm, fan_control_mode}; throws an Error with fanCode and
// statusCode: no_fan 503, manual_unsupported 503, thermal_limit 409,
// write_failed 503, restore_failed 500.
//
// A positive speed needs the user_space governor and a CPU below FAN_RESTORE_C;
// otherwise it is refused and a zone found out of kernel control is handed back.
// A write that fails after the takeover hands the zone back (by the retained
// path, with a direct readback) before the error returns, and only a hand-back
// that cannot be confirmed changes the answer to restore_failed.
// Speed 0 on a zone the kernel already controls writes nothing: pwm1 is not
// touched, because the governor would not write it again until a target changes.
function applyFanSpeed(fs, speed, options) {
  const opts = options || {};
  const warn = typeof opts.warn === 'function' ? opts.warn : () => {};
  const level = Math.max(0, Math.min(255, Math.round(Number(speed))));
  if (!Number.isFinite(level)) throw fanError('write_failed', 'speed must be a number', 400);
  const ctrl = findFanControl(fs, warnProbe(warn, false));
  if (!ctrl) throw fanError('no_fan', 'fan hardware not found', 503);

  if (ctrl.type !== 'hwmon') {
    try {
      applyRawPwm(fs, ctrl, level, warn);
    } catch (e) {
      throw fanError('write_failed', errText(e), 503, e);
    }
    return { speed: level, applied_pwm: readFanState(fs).value, fan_control_mode: null };
  }

  const zone = resolveThermalZone(fs);
  if (zone && zone.lookupError) throw fanError('thermal_unavailable', 'thermal zone lookup failed', 503, zone.lookupError);
  // Hand the zone back from a failed or refused manual request; restore_failed
  // replaces the original error, which stays on .cause.
  const handBack = (target, tempC, cause) => {
    try {
      return handBackToKernel(fs, ctrl, target, tempC);
    } catch (restoreError) {
      if (cause && !restoreError.cause) restoreError.cause = cause;
      throw restoreError;
    }
  };

  if (level === 0) {
    if (!zone) {
      // No governor bound to this fan: 0 simply means off.
      try {
        fs.writeFileSync(ctrl.path + '/pwm1', '0');
      } catch (e) {
        throw fanError('write_failed', errText(e), 503, e);
      }
    } else if (zone.state !== 'auto') {
      const handed = handBack(restoreTarget(zone), readZoneTempC(fs, zone));
      if (handed.pwmError) throw fanError('write_failed', errText(handed.pwmError), 503, handed.pwmError);
    }
  } else {
    if (zone) {
      const tempC = readZoneTempC(fs, zone);
      if (zone.availablePolicies.indexOf('user_space') === -1) {
        if (zone.state !== 'auto') handBack(restoreTarget(zone), tempC);
        throw fanError('manual_unsupported',
          'manual fan speed needs the user_space thermal governor, which this kernel does not provide; kernel thermal control retained',
          503);
      }
      if (zone.mode !== 'enabled') {
        handBack(restoreTarget(zone), tempC);
        throw fanError('manual_unsupported', 'kernel thermal zone must be enabled before manual fan control; retry after recovery', 503);
      }
      if (tempC === null || tempC >= FAN_RESTORE_C) {
        if (zone.state !== 'auto') handBack(restoreTarget(zone), tempC);
        throw fanError('thermal_limit',
          tempC === null
            ? 'CPU temperature unreadable; kernel thermal control retained'
            : 'CPU at ' + tempC.toFixed(1) + ' C; kernel thermal control retained at ' + FAN_RESTORE_C + ' C and above',
          409);
      }
      if (zone.policy !== 'user_space') {
        // From here on the zone counts as taken, even if the write throws: the
        // retained target is what every rollback below goes through.
        const target = { path: zone.path, mode: zone.mode, policy: 'user_space' };
        try {
          fs.writeFileSync(zone.path + '/policy', 'user_space');
          if (readTrimmed(fs, zone.path + '/policy') !== 'user_space') throw new Error('policy did not read back as user_space');
        } catch (e) {
          handBack(target, readZoneTempC(fs, zone), e);
          throw fanError('write_failed', errText(e), 503, e);
        }
      }
      try {
        fs.writeFileSync(ctrl.path + '/pwm1_enable', '1');
        fs.writeFileSync(ctrl.path + '/pwm1', String(level));
      } catch (e) {
        handBack({ path: zone.path, mode: zone.mode, policy: 'user_space' }, readZoneTempC(fs, zone), e);
        throw fanError('write_failed', errText(e), 503, e);
      }
      // A deliberate manual speed supersedes the pending startup restore.
      thermalSafetyState.forceRestore = false;
    } else {
      try {
        fs.writeFileSync(ctrl.path + '/pwm1_enable', '1');
        fs.writeFileSync(ctrl.path + '/pwm1', String(level));
      } catch (e) {
        throw fanError('write_failed', errText(e), 503, e);
      }
    }
  }
  const state = readFanState(fs);
  return { speed: level, applied_pwm: state.value, fan_control_mode: state.control };
}

// Called from the 60 s Persist Gateway Health tick, before anything else in it.
// Hands the zone back to the kernel when:
//  - it is out of kernel control and the CPU is at FAN_RESTORE_C or above, or
//    its temperature cannot be read;
//  - it is out of kernel control and forceRestore is set (the first tick of a
//    Node-RED process, or the tick after a failed hand-back);
//  - its mode or policy cannot be read at all (unsafe until shown otherwise).
// pwm1 is set first (see handBackToKernel). Never throws.
// Returns {action: 'none'|'restored'|'restore_failed', reason?, tempC?, pwmFailed?}.
// A manual speed on a CPU below FAN_RESTORE_C, with nothing forcing a restore,
// is left alone. That is the bounded part: nothing here runs while Node-RED is
// stopped or hung. See "Fan telemetry/control" in docs/api/sync-endpoints.md.
function enforceThermalSafety(fs, warn) {
  const say = typeof warn === 'function' ? warn : () => {};
  let zone = null;
  let ctrl = null;
  try {
    ctrl = findFanControl(fs);
    zone = resolveThermalZone(fs);
    if (zone && zone.lookupError) {
      if (!ctrl && isAbsence(zone.lookupError)) return { action: 'none' };
      throw zone.lookupError;
    }
  } catch (e) {
    thermalSafetyState.forceRestore = true;
    say('Thermal safety: zone lookup failed: ' + errText(e));
    return { action: 'restore_failed' };
  }
  if (!zone) return { action: 'none' };
  if (zone.state === 'auto') {
    thermalSafetyState.forceRestore = false;
    return { action: 'none' };
  }
  const tempC = readZoneTempC(fs, zone);
  const hot = tempC === null || tempC >= FAN_RESTORE_C;
  if (zone.state === 'manual' && !hot && !thermalSafetyState.forceRestore) return { action: 'none', tempC };
  let reason;
  if (tempC === null) reason = 'CPU temperature unreadable';
  else if (hot) reason = 'CPU at ' + tempC.toFixed(1) + ' C (>= ' + FAN_RESTORE_C + ' C)';
  else if (zone.state === 'manual') reason = 'manual fan speed carried over a Node-RED start or a failed hand-back';
  else reason = 'thermal control state unreadable (mode ' + zone.mode + ', policy ' + zone.policy + ')';
  try {
    const handed = handBackToKernel(fs, ctrl, restoreTarget(zone), tempC);
    if (handed.pwmError) say('Thermal safety PWM hand-back failed: ' + errText(handed.pwmError));
    thermalSafetyState.forceRestore = false;
    say('Thermal safety override: ' + reason + '; kernel thermal control restored, manual fan speed cancelled');
    return { action: 'restored', reason, tempC, ...(handed.pwmError ? { pwmFailed: true } : {}) };
  } catch (e) {
    say('Thermal safety override FAILED: ' + reason + '; ' + errText(e));
    return { action: 'restore_failed', reason, tempC };
  }
}

module.exports = {
  structuralSignature,
  gatherEdgeHealth,
  compareByCodepoint,
  registerStartup,
  readCrashState,
  isAuthRejection,
  recordError,
  rtcHealth,
  readPayloadState,
  refreshGlobal,
  FAN_RESTORE_C,
  FAN_IDLE_C,
  FAN_SAFE_PWM,
  resetThermalSafetyState,
  warnProbe,
  findFanControl,
  resolveThermalZone,
  readFanState,
  applyFanSpeed,
  enforceThermalSafety
};
