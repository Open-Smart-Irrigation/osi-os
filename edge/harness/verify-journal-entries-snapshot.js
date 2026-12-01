'use strict';

// Exercise the pinned Journal reader and the actual shared DatabaseFacade.
// The trace compares the selected rows and dependent reads with the Go adapter.
const assert = require('node:assert/strict');
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');

const repo = path.resolve(__dirname, '../..');
const modules = path.join(repo, 'conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red');
const { Database } = require(path.join(modules, 'osi-db-helper'));
const journal = require(path.join(modules, 'osi-journal/api'));
const scope = require(path.join(modules, 'osi-scope-helper'));
const fixture = name => fs.readFileSync(path.join(__dirname, 'fixtures', name), 'utf8');
const mode = process.argv[2];
assert(['legacy', 'scoped'].includes(mode));
assert.equal(process.versions.node, '20.18.3');

async function run() {
  const scratch = fs.mkdtempSync(path.join(os.tmpdir(), 'osi-journal-snapshot-'));
  try {
    const file = path.join(scratch, 'farm #? %.db');
    fs.copyFileSync(path.join(repo, 'database/farming.db'), file);
    const writer = new Database(file);
    await writer.exec(fixture('wp15-entries-snapshot.sql'));
    const version = await writer.get('SELECT sqlite_version() AS version');
    assert.equal(version.version, '3.44.2');
    assert.equal((await writer.get('PRAGMA journal_mode')).journal_mode, 'wal');
    const principal = {
      user_id: 5101,
      owner_user_uuid: '51010000-0000-4000-8000-000000000001',
      gateway_device_eui: '0016C001F1000001',
      scope,
      scoped: mode === 'scoped',
    };
    let writerCommitted = false;
    class ObservedDatabase extends Database {
      readSnapshot(read) {
        return super.readSnapshot(snapshot => read({
          get: snapshot.get,
          all: async (sql, params) => {
            const rows = await snapshot.all(sql, params);
            if (!writerCommitted && sql.startsWith('SELECT e.* FROM journal_entries AS e WHERE ')) {
              assert.equal(rows.length, 3);
              await writer.transaction(tx => tx.exec(fixture('wp15-entries-snapshot-writer.sql')));
              assert.equal((await writer.get("SELECT count(*) AS n FROM journal_entries WHERE note='new-note'")).n, 2);
              assert.equal((await writer.get("SELECT count(*) AS n FROM journal_entry_values WHERE value_text='new-value'")).n, 2);
              assert.equal((await writer.get("SELECT count(*) AS n FROM journal_crop_cycles WHERE variety IN ('new-live','new-closed')")).n, 2);
              writerCommitted = true;
            }
            return rows;
          },
        }));
      }
    }
    const reader = new ObservedDatabase(file);
    const old = await journal.listEntries(reader, { limit: 2 }, principal);
    assert(writerCommitted, 'writer did not commit while reader paused');
    const fresh = await journal.listEntries(reader, { limit: 2 }, principal);
    const trace = page => ({
      rows: page.entries.map(row => [
        row.entry_uuid, row.note, row.values[0].value_text,
        row.season_variety ?? '', row.closed_crop_variety ?? '',
      ]),
      anchor: JSON.parse(Buffer.from(page.next_cursor, 'base64url')).slice(0, 2),
    });
    const result = { mode, old: trace(old), fresh: trace(fresh) };
    const live = '51030000-0000-4000-8000-000000000001';
    const closed = '51030000-0000-4000-8000-000000000002';
    assert.deepEqual(result.old, {
      rows: [[live, 'old-note', 'old-value', 'old-live', ''], [closed, 'old-note', 'old-value', '', 'old-closed']],
      anchor: ['2026-06-01T22:00:00.000Z', closed],
    });
    assert.deepEqual(result.fresh, {
      rows: [[closed, 'new-note', 'new-value', '', 'new-closed'], [live, 'new-note', 'new-value', 'new-live', '']],
      anchor: ['2026-06-01T22:30:00.000Z', live],
    });
    console.log('Node ' + process.versions.node + ' SQLite ' + version.version);
    console.log('WP15-SNAPSHOT ' + JSON.stringify(result));
    await reader.close();
    await writer.close();
  } finally {
    fs.rmSync(scratch, { recursive: true, force: true });
  }
}

const watchdog = setTimeout(() => {
  console.error('writer did not commit while reader paused, or read did not complete');
  process.exit(1);
}, 10000);
run().catch(error => {
  console.error(error);
  process.exitCode = 1;
}).finally(() => clearTimeout(watchdog));
