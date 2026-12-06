'use strict';

const { DatabaseSync } = require('node:sqlite');

// Record selected row effects in the same transaction as the observed write.
// A rollback discards its journal entries. The integer sequence is local to
// the disposable fixture and orders writes across these tables.
const projections = {
  valve_actuation_expectations: ['expectation_id', 'device_eui', 'command_id', 'commanded_duration_seconds',
    'reconciliation_state', 'cancel_reason', 'transport_json'],
  applied_commands: ['command_id', 'device_eui', 'command_type', 'originator', 'result', 'result_detail'],
  command_ack_outbox: ['id', 'command_id', 'payload_json', 'delivered_at'],
  irrigation_events: ['id', 'event_uuid', 'valve_deveui', 'action', 'duration_minutes', 'reason', 'payload_json'],
  sync_outbox: ['event_uuid', 'aggregate_type', 'aggregate_key', 'op', 'sync_version', 'payload_json'],
};

const concurrentProjections = {
  ...projections,
  valve_actuation_expectations: null,
  valve_once_dispatch_intents: ['schedule_uuid', 'device_eui', 'command_id', 'state', 'attempted_at'],
  valve_schedules: ['schedule_uuid', 'device_eui', 'once_state', 'once_fired_at', 'sync_version'],
  irrigation_schedules: ['irrigation_zone_id', 'enabled', 'last_triggered_at', 'sync_version'],
  valve_schedule_pushes: ['device_eui', 'purpose', 'state', 'error', 'payload_hex'],
  valve_settings: ['device_eui', 'last_clock_sync_queued_at', 'conditional_control_json'],
  devices: ['deveui', 'current_state', 'target_state', 'updated_at', 'deleted_at'],
  actuator_log: ['deveui', 'action', 'duration_minutes', 'reason'],
  device_data: ['deveui', 'uplink_key', 'recorded_at', 'ambient_temperature',
    'relative_humidity', 'light_lux', 'bat_v'],
  irrigation_occurrences: null,
  irrigation_policies: ['policy_uuid', 'zone_uuid', 'enabled', 'sync_version'],
  sync_history_dirty_keys: null,
  zone_valve_assignments: null,
  sync_link_state: ['peer_node', 'linked'],
};

function observeSql(file, { concurrent = false, abortSnapshot = false } = {}) {
  const db = new DatabaseSync(file);
  try {
    db.exec('PRAGMA busy_timeout=5000');
    db.exec(`BEGIN;
      CREATE TABLE trace_effects(seq INTEGER PRIMARY KEY, table_name TEXT, operation TEXT,
        row_json TEXT, sqlite_ms INTEGER);`);
    if (!concurrent) db.exec(`CREATE TRIGGER trace_fail_acceptance BEFORE UPDATE OF transport_json ON valve_actuation_expectations
      WHEN json_extract(NEW.transport_json, '$.phase') = 'ACCEPTED'
      BEGIN
        SELECT RAISE(ABORT, 'synthetic acceptance persistence fault');
      END;`);
    if (abortSnapshot) {
      for (const op of ['INSERT', 'UPDATE']) {
        db.exec(`CREATE TRIGGER trace_abort_snapshot_${op} BEFORE ${op} ON valve_actuation_expectations
          WHEN json_type(NEW.transport_json, '$.effect_snapshot') = 'object'
          BEGIN SELECT RAISE(ABORT, 'trace snapshot abort ${op}'); END;`);
      }
    }
    for (const [table, projection] of Object.entries(concurrent ? concurrentProjections : projections)) {
      const columns = projection ?? db.prepare(`PRAGMA table_info(${table})`).all().map(column => column.name);
      if (!columns.length) throw new Error('missing trace table: ' + table);
      for (const operation of ['INSERT', 'UPDATE', 'DELETE']) {
        const record = operation === 'DELETE' ? 'OLD' : 'NEW';
        const fields = columns.map(column => {
          const value = `${record}."${column}"`;
          return `'${column}', CASE typeof(${value}) WHEN 'blob' THEN json_object('$blob', hex(${value}))
            WHEN 'text' THEN ${value} || '' ELSE ${value} END`;
        }).join(', ');
        db.exec(`CREATE TRIGGER trace_${table}_${operation} AFTER ${operation} ON ${table}
          BEGIN
            INSERT INTO trace_effects(table_name, operation, row_json, sqlite_ms)
            VALUES ('${table}', '${operation}', json_object(${fields}),
              CAST(round(unixepoch('subsec') * 1000) AS INTEGER));
          END;`);
      }
    }
    db.exec('COMMIT');
    const effects = db.prepare('SELECT * FROM trace_effects WHERE seq > ? ORDER BY seq');
    const current = db.prepare(`SELECT expectation_id, ${concurrent ? 'device_eui, command_id, ' : ''}reconciliation_state,
      json_extract(transport_json, '$.phase') AS phase,
      json_extract(transport_json, '$.queue_id') AS queue_id${concurrent ? ", json_extract(transport_json, '$.proof') AS proof" : ''}
      FROM valve_actuation_expectations ORDER BY rowid`);
    const attempt = concurrent && db.prepare('SELECT command_id, state, attempted_at FROM valve_once_dispatch_intents');
    const schedule = concurrent && db.prepare('SELECT once_state FROM valve_schedules');
    const history = concurrent && db.prepare('SELECT count(*) AS count FROM device_data WHERE deveui = ?');
    let seen = 0;
    return {
      state: () => current.all().map(row => ({ ...row })),
      attempt: () => attempt.get(),
      schedule: () => schedule.get(),
      historyCount: device => history.get(device).count,
      valveReport(device) {
        const state = db.prepare('SELECT current_state, updated_at FROM devices WHERE deveui=?').get(device);
        const rows = db.prepare('SELECT id, recorded_at, uplink_key FROM device_data WHERE deveui=? ORDER BY id').all(device);
        return { ...state, history: rows.map(row => ({ ...row })) };
      },
      armReportCommitFault(device, uplinkKey) {
        // The INSERT and UPDATE can execute. The missing parent rejects COMMIT.
        db.exec(`CREATE TABLE trace_report_parent(id INTEGER PRIMARY KEY);
          CREATE TABLE trace_report_fault(id INTEGER REFERENCES trace_report_parent(id) DEFERRABLE INITIALLY DEFERRED);
          CREATE TABLE trace_report_fault_owner(deveui TEXT, uplink_key TEXT);
          CREATE TRIGGER trace_report_commit_fault AFTER INSERT ON device_data
          WHEN EXISTS (SELECT 1 FROM trace_report_fault_owner WHERE deveui=NEW.deveui AND uplink_key=NEW.uplink_key)
          BEGIN INSERT INTO trace_report_fault VALUES (1); END;`);
        db.prepare('INSERT INTO trace_report_fault_owner VALUES (?, ?)').run(device, uplinkKey);
      },
      reportFaultRows() { return db.prepare('SELECT count(*) AS n FROM trace_report_fault').get().n; },
      clearReportCommitFault() { db.exec('DELETE FROM trace_report_fault_owner'); },
      auditCount: () => db.prepare('SELECT count(*) AS n FROM actuator_log').get().n,
      openAuditCount(device, minutes) {
        return db.prepare(`SELECT count(*) AS n FROM actuator_log
          WHERE deveui=? AND action='OPEN_FOR_DURATION' AND duration_minutes=?`).get(device, minutes).n;
      },
      closeBookkeeping(device, command) {
        return db.prepare(`SELECT
          (SELECT count(*) FROM applied_commands WHERE device_eui=? AND command_id=? AND result='APPLIED') AS ledger,
          (SELECT count(*) FROM actuator_log WHERE deveui=? AND action='CLOSE' AND reason='manual_gui') AS audit`)
          .get(device, command, device);
      },
      dailyWriteState(zone, policy) {
        return db.prepare(`SELECT
          (SELECT count(*) FROM irrigation_schedules WHERE irrigation_zone_id=? AND enabled=1 AND threshold_kpa=30) AS saved,
          (SELECT enabled FROM irrigation_policies WHERE policy_uuid=?) AS policyEnabled`).get(zone, policy);
      },
      onceSettlement(schedule) {
        return db.prepare(`SELECT s.once_state,s.fire_at,i.state AS intent_state,i.command_id,
          (SELECT count(*) FROM irrigation_events WHERE valve_deveui=s.device_eui AND action='SKIP'
            AND reason='one_time_missed' AND json_extract(payload_json,'$.schedule_uuid')=s.schedule_uuid) AS missed
          FROM valve_schedules s LEFT JOIN valve_once_dispatch_intents i ON i.schedule_uuid=s.schedule_uuid
          WHERE s.schedule_uuid=?`).get(schedule);
      },
      target: device => db.prepare('SELECT target_state FROM devices WHERE deveui=?').get(device).target_state,
      reported: device => db.prepare('SELECT current_state FROM devices WHERE deveui=?').get(device).current_state,
      schedulerState(device) {
        const rows = (sql, ...args) => db.prepare(sql).all(...args).map(row => ({ ...row }));
        return {
          dailySchedule: rows('SELECT * FROM irrigation_schedules ORDER BY id'),
          valveSchedules: rows('SELECT * FROM valve_schedules WHERE device_eui=? ORDER BY id', device),
          decision: rows(`SELECT event_uuid, valve_deveui, action, duration_minutes, reason, payload_json
            FROM irrigation_events ORDER BY id`).map(row => ({ ...row, payload_json: JSON.parse(row.payload_json) })),
          deviceState: rows('SELECT deveui, current_state, target_state FROM devices WHERE deveui=?', device),
          clockSettings: rows(`SELECT device_eui, scheduler_status, skip_today_date,
            last_clock_sync_queued_at, last_clock_sync_acked_at FROM valve_settings WHERE device_eui=?`, device),
          clockPushes: rows(`SELECT device_eui, purpose, weekday, fport, payload_hex, plan_hash, state, ack_status,
            queued_at, acked_at, error, json_extract(transport_json, '$.phase') AS phase,
            json_extract(transport_json, '$.queue_id') AS queue_id
            FROM valve_schedule_pushes WHERE device_eui=? ORDER BY rowid`, device),
          expectations: rows(`SELECT device_eui, commanded_at, expected_close_at, commanded_duration_seconds,
            reconciliation_state, trigger, json_extract(transport_json, '$.phase') AS phase,
            json_extract(transport_json, '$.queue_id') AS queue_id
            FROM valve_actuation_expectations WHERE device_eui=? ORDER BY rowid`, device),
          onceIntents: rows(`SELECT device_eui, schedule_uuid, state, attempted_at
            FROM valve_once_dispatch_intents WHERE device_eui=? ORDER BY rowid`, device),
          actuatorLog: rows(`SELECT deveui, irrigation_zone_id, action, duration_minutes, reason
            FROM actuator_log WHERE deveui=? ORDER BY id`, device),
        };
      },
      unlinked() {
        return db.prepare('SELECT count(*) AS n FROM sync_link_state WHERE linked=1').get().n === 0 &&
          db.prepare('SELECT count(*) AS n FROM sync_history_dirty_keys').get().n === 0;
      },
      historyFixtures(sensor, valve) {
        const device = db.prepare('SELECT type_id FROM devices WHERE deveui=? AND deleted_at IS NULL');
        return device.get(sensor)?.type_id === 'KIWI_SENSOR' && device.get(valve)?.type_id === 'STREGA_VALVE';
      },
      integrity: () => db.prepare('PRAGMA integrity_check').all().map(row => row.integrity_check),
      lockWriter() {
        db.exec('BEGIN IMMEDIATE');
        return () => db.exec('ROLLBACK');
      },
      clearFault: () => db.exec('DROP TRIGGER trace_fail_acceptance'),
      drain(events) {
        for (const row of effects.all(seen)) {
          const event = { type: 'sql-effect', source: 'sqlite-committed-trigger', table: row.table_name,
            operation: row.operation, row: JSON.parse(row.row_json) };
          if (concurrent) Object.assign(event, { journalSeq: row.seq, sqliteMs: row.sqlite_ms });
          events.push(event);
          seen = row.seq;
        }
      },
      close: () => db.close(),
    };
  } catch (error) {
    db.close();
    throw error;
  }
}

module.exports = { observeSql };
