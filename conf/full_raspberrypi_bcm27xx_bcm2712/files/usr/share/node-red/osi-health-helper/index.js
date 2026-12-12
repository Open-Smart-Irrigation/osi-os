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
// behaves at pwm1 == 0. It does not detach the fan from thermal_zone0, whose
// step_wise governor rewrites pwm1 from the CPU temperature about once a
// second. Holding a manual speed therefore means taking the thermal zone out
// of the loop: policy "user_space" when the kernel has it (the zone stays
// enabled, so the critical trip still shuts the board down), otherwise
// mode "disabled", which also turns off the critical trip while it lasts.
// enforceThermalSafety() hands the zone back to the kernel from the 60 s health
// tick. See docs/api/sync-endpoints.md, "Fan telemetry/control".
// ---------------------------------------------------------------------------
const HWMON_ROOT = '/sys/class/hwmon';
const THERMAL_ROOT = '/sys/class/thermal';
const RAW_PWM_CHIP = '/sys/class/pwm/pwmchip2';
const RAW_PWM_PERIOD = 41566;
// Active trip 4 of the Pi 5 device tree (75 C) is the top cooling level.
const FAN_RESTORE_C = 75;
// A manual speed is not taken on above this; the kernel is already ramping the
// fan up here and the 60 s tick must not be the only thing between the board
// and the restore threshold. 5 C below the restore threshold (trip hysteresis).
const FAN_ENGAGE_MAX_C = 70;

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

// The thermal zone whose cooling device is the pwm-fan, with its current
// control state; null when none is bound (Pi 4, unbound driver, no sysfs).
function resolveThermalZone(fs) {
  let zones;
  try {
    zones = fs.readdirSync(THERMAL_ROOT);
  } catch (_) {
    return null;
  }
  for (const zoneName of zones) {
    if (!/^thermal_zone\d+$/.test(zoneName)) continue;
    const zonePath = THERMAL_ROOT + '/' + zoneName;
    let entries;
    try {
      entries = fs.readdirSync(zonePath);
    } catch (_) {
      continue;
    }
    for (const entry of entries) {
      if (!/^cdev\d+$/.test(entry)) continue;
      if (readTrimmed(fs, zonePath + '/' + entry + '/type') !== 'pwm-fan') continue;
      const mode = readTrimmed(fs, zonePath + '/mode');
      const policy = readTrimmed(fs, zonePath + '/policy');
      const available = (readTrimmed(fs, zonePath + '/available_policies') || '').split(/\s+/).filter(Boolean);
      return {
        path: zonePath,
        mode,
        policy,
        availablePolicies: available,
        manual: mode === 'disabled' || policy === 'user_space'
      };
    }
  }
  return null;
}

function readZoneTempC(fs, zone) {
  const raw = zone ? readTrimmed(fs, zone.path + '/temp') : null;
  const milli = raw === null ? NaN : Number(raw);
  return Number.isFinite(milli) ? milli / 1000 : null;
}

// Hand the zone back to the kernel: policy user_space -> step_wise, mode
// disabled -> enabled. Attempts both, re-reads, and throws if it is still not
// back under kernel control.
function restoreThermalZone(fs, zone) {
  if (!zone) return;
  const problems = [];
  if (zone.policy === 'user_space') {
    try {
      fs.writeFileSync(zone.path + '/policy', 'step_wise');
    } catch (e) {
      problems.push('policy: ' + errText(e));
    }
  }
  if (zone.mode === 'disabled') {
    try {
      fs.writeFileSync(zone.path + '/mode', 'enabled');
    } catch (e) {
      problems.push('mode: ' + errText(e));
    }
  }
  const after = resolveThermalZone(fs);
  if (after && after.manual) {
    throw fanError('restore_failed',
      'kernel thermal control could not be restored' + (problems.length ? ' (' + problems.join('; ') + ')' : ''),
      500);
  }
}

function readRawPwmValue(fs, ctrl) {
  const chan = ctrl.path + '/pwm3';
  const period = parseInt(String(fs.readFileSync(chan + '/period', 'utf8')).trim(), 10);
  const duty = parseInt(String(fs.readFileSync(chan + '/duty_cycle', 'utf8')).trim(), 10);
  return Math.round((1 - duty / period) * 255);
}

// What the gateway reports: {available, type, value, control}. value is the
// 0-255 PWM or null when it could not be read; control is 'auto' or 'manual'
// when a pwm-fan thermal zone is bound and null when the kernel's thermal
// control cannot be observed (raw PWM, unbound fan).
function readFanState(fs, probe) {
  const ctrl = findFanControl(fs, probe);
  if (!ctrl) return { available: false, type: null, value: null, control: null };
  let value = null;
  try {
    value = ctrl.type === 'hwmon'
      ? (parseInt(String(fs.readFileSync(ctrl.path + '/pwm1', 'utf8')).trim(), 10) || 0)
      : readRawPwmValue(fs, ctrl);
    if (!Number.isFinite(value)) value = null;
  } catch (_) {
    value = null;
  }
  let control = null;
  if (ctrl.type === 'hwmon') {
    const zone = resolveThermalZone(fs);
    if (zone) control = zone.manual ? 'manual' : 'auto';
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

// Set the fan to speed 0-255 (0 = hand the fan back to the kernel). Returns
// {speed, applied_pwm, fan_control_mode}; throws an Error with fanCode and
// statusCode: no_fan 503, thermal_limit 409, write_failed 503, restore_failed 500.
// A manual speed never leaves the kernel's thermal control switched off after a
// failed write: the zone is handed back before the error is thrown, and only if
// that also fails does the error say restore_failed.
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
  if (level === 0) {
    let writeError = null;
    try {
      fs.writeFileSync(ctrl.path + '/pwm1', '0');
    } catch (e) {
      writeError = e;
    }
    restoreThermalZone(fs, zone);
    if (writeError) throw fanError('write_failed', errText(writeError), 503, writeError);
  } else {
    if (zone) {
      const tempC = readZoneTempC(fs, zone);
      if (tempC === null || tempC >= FAN_ENGAGE_MAX_C) {
        restoreThermalZone(fs, zone);
        throw fanError('thermal_limit',
          tempC === null
            ? 'CPU temperature unreadable; kernel thermal control retained'
            : 'CPU at ' + tempC.toFixed(1) + ' C; kernel thermal control retained above ' + FAN_ENGAGE_MAX_C + ' C',
          409);
      }
      try {
        if (zone.availablePolicies.indexOf('user_space') !== -1) fs.writeFileSync(zone.path + '/policy', 'user_space');
        else fs.writeFileSync(zone.path + '/mode', 'disabled');
      } catch (e) {
        restoreThermalZone(fs, resolveThermalZone(fs) || zone);
        throw fanError('write_failed', errText(e), 503, e);
      }
    }
    try {
      fs.writeFileSync(ctrl.path + '/pwm1_enable', '1');
      fs.writeFileSync(ctrl.path + '/pwm1', String(level));
    } catch (e) {
      if (zone) restoreThermalZone(fs, resolveThermalZone(fs) || zone);
      throw fanError('write_failed', errText(e), 503, e);
    }
  }
  const state = readFanState(fs);
  return { speed: level, applied_pwm: state.value, fan_control_mode: state.control };
}

// Called from the 60 s Persist Gateway Health tick, before anything else in it.
// While a manual speed holds the zone out of kernel control, give it back at
// FAN_RESTORE_C or above, or when the temperature cannot be read. Never throws.
// Returns {action: 'none'|'restored'|'restore_failed', reason?, tempC?}.
// This is a bounded 60 s check, not a guarantee: see the list of what it does
// not cover in docs/api/sync-endpoints.md ("Fan telemetry/control").
function enforceThermalSafety(fs, warn) {
  const say = typeof warn === 'function' ? warn : () => {};
  let zone = null;
  try {
    zone = resolveThermalZone(fs);
  } catch (e) {
    say('Thermal safety: zone lookup failed: ' + errText(e));
    return { action: 'none' };
  }
  if (!zone || !zone.manual) return { action: 'none' };
  const tempC = readZoneTempC(fs, zone);
  if (tempC !== null && tempC < FAN_RESTORE_C) return { action: 'none', tempC };
  const reason = tempC === null ? 'CPU temperature unreadable' : 'CPU at ' + tempC.toFixed(1) + ' C (>= ' + FAN_RESTORE_C + ' C)';
  try {
    restoreThermalZone(fs, zone);
    say('Thermal safety override: ' + reason + '; kernel thermal control restored, manual fan speed cancelled');
    return { action: 'restored', reason, tempC };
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
  FAN_ENGAGE_MAX_C,
  warnProbe,
  findFanControl,
  resolveThermalZone,
  readFanState,
  applyFanSpeed,
  enforceThermalSafety
};
