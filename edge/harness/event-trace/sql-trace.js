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
  valve_once_dispatch_intents: ['schedule_uuid', 'device_eui', 'command_id', 'state', 'attempted_at'],
  valve_schedules: ['schedule_uuid', 'device_eui', 'once_state', 'once_fired_at', 'sync_version'],
  valve_schedule_pushes: ['device_eui', 'purpose', 'state', 'error', 'payload_hex'],
  valve_settings: ['device_eui', 'last_clock_sync_queued_at', 'conditional_control_json'],
  devices: ['deveui', 'current_state', 'target_state', 'updated_at', 'deleted_at'],
  actuator_log: ['deveui', 'action', 'duration_minutes', 'reason'],
  device_data: ['deveui', 'uplink_key', 'recorded_at', 'ambient_temperature',
    'relative_humidity', 'light_lux', 'bat_v'],
};

function observeSql(file, { concurrent = false } = {}) {
  const db = new DatabaseSync(file);
  try {
    db.exec('PRAGMA busy_timeout=5000');
    db.exec(`BEGIN;
      CREATE TABLE trace_effects(seq INTEGER PRIMARY KEY, table_name TEXT, operation TEXT, row_json TEXT);`);
    if (!concurrent) db.exec(`CREATE TRIGGER trace_fail_acceptance BEFORE UPDATE OF transport_json ON valve_actuation_expectations
      WHEN json_extract(NEW.transport_json, '$.phase') = 'ACCEPTED'
      BEGIN
        SELECT RAISE(ABORT, 'synthetic acceptance persistence fault');
      END;`);
    for (const [table, columns] of Object.entries(concurrent ? concurrentProjections : projections)) {
      for (const operation of ['INSERT', 'UPDATE', 'DELETE']) {
        const record = operation === 'DELETE' ? 'OLD' : 'NEW';
        const fields = columns.map(column => `'${column}', ${record}.${column}`).join(', ');
        db.exec(`CREATE TRIGGER trace_${table}_${operation} AFTER ${operation} ON ${table}
          BEGIN
            INSERT INTO trace_effects(table_name, operation, row_json)
            VALUES ('${table}', '${operation}', json_object(${fields}));
          END;`);
      }
    }
    db.exec('COMMIT');
    const effects = db.prepare('SELECT * FROM trace_effects WHERE seq > ? ORDER BY seq');
    const current = db.prepare(`SELECT expectation_id, reconciliation_state,
      json_extract(transport_json, '$.phase') AS phase,
      json_extract(transport_json, '$.queue_id') AS queue_id
      FROM valve_actuation_expectations ORDER BY rowid`);
    const attempt = concurrent && db.prepare('SELECT command_id, state FROM valve_once_dispatch_intents');
    const schedule = concurrent && db.prepare('SELECT once_state FROM valve_schedules');
    const history = concurrent && db.prepare('SELECT count(*) AS count FROM device_data WHERE deveui = ?');
    let seen = 0;
    return {
      state: () => current.all().map(row => ({ ...row })),
      attempt: () => attempt.get(),
      schedule: () => schedule.get(),
      historyCount: device => history.get(device).count,
      integrity: () => db.prepare('PRAGMA integrity_check').all().map(row => row.integrity_check),
      lockWriter() {
        db.exec('BEGIN IMMEDIATE');
        return () => db.exec('ROLLBACK');
      },
      clearFault: () => db.exec('DROP TRIGGER trace_fail_acceptance'),
      drain(events) {
        for (const row of effects.all(seen)) {
          events.push({ type: 'sql-effect', source: 'sqlite-committed-trigger', table: row.table_name,
            operation: row.operation, row: JSON.parse(row.row_json) });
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
