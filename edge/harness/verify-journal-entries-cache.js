'use strict';

// Observe the shared cache after the factory scope retry starts from an older
// SQLite snapshot. A mutation invalidates exactly once at its commit boundary.
const assert = require('node:assert/strict');
const crypto = require('node:crypto');
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');

const repo = path.resolve(__dirname, '../..');
const modules = path.join(repo, 'conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red');
const { Database } = require(path.join(modules, 'osi-db-helper'));
const journal = require(path.join(modules, 'osi-journal/api'));
const scope = require(path.join(modules, 'osi-scope-helper'));
const uuid = '51010000-0000-4000-8000-000000000001';
const secret = 'synthetic-smoke-secret';
assert.equal(process.versions.node, '20.18.3');

async function run() {
  const root = fs.mkdtempSync(path.join(os.tmpdir(), 'osi-entries-scope-'));
  try {
    const fixture = path.join(root, 'fixture.db');
    fs.copyFileSync(path.join(repo, 'database/farming.db'), fixture);
    const writer = new Database(fixture);
    await writer.exec(fs.readFileSync(path.join(__dirname, 'fixtures/wp15-entries-snapshot.sql'), 'utf8'));
    const version = await writer.get('SELECT sqlite_version() AS version');
    assert.equal(version.version, '3.44.2');
    assert.equal((await writer.get('PRAGMA journal_mode')).journal_mode, 'wal');
    let loads = 0;
    class ObservedDatabase extends Database {
      constructor() { super(fixture); }
      readSnapshot(read) {
        return super.readSnapshot(snapshot => read({
          get: async (sql, args) => {
            const row = await snapshot.get(sql, args);
            if (sql.startsWith('SELECT id, username, role, disabled_at, user_uuid FROM users')) {
              loads++;
              if (loads === 1) {
                await writer.transaction(tx => tx.run(
                  'UPDATE users SET disabled_at=? WHERE user_uuid=?', ['2026-06-02T07:00:00.000Z', uuid]
                ));
                scope.invalidateScope(uuid);
              }
            }
            return row;
          },
          all: snapshot.all,
        }));
      }
    }

    const claims = Buffer.from(JSON.stringify({ userId: 5101, username: 'snapshot-fixture', exp: 4102444800000 })).toString('base64url');
    const signature = crypto.createHmac('sha256', secret).update(claims).digest('base64url');
    const get = route => journal.handleHttpRequest({
      msg: { req: { method: 'GET', path: '/api/journal/' + route, headers: { authorization: 'Bearer ' + claims + '.' + signature } } },
      Database: ObservedDatabase,
      scope,
      scopedMode: true,
      environment: { authTokenSecret: secret, deviceEui: '0016C001F1000001', deviceEuiConfidence: 'authoritative' },
    });
    const first = await get('entries');
    assert.equal(loads, 2);
    assert.equal(first.statusCode, 200);
    assert.equal(first.payload.entries.length, 3);
    assert.equal((await writer.get('SELECT disabled_at FROM users WHERE user_uuid=?', [uuid])).disabled_at, '2026-06-02T07:00:00.000Z');
    const next = await get('entries');
    const catalog = await get('catalog');
    assert.equal(loads, 2, 'the next request missed the shared scope cache');
    assert.equal(next.statusCode, 200);
    assert.equal(catalog.statusCode, 200);
    assert.equal(catalog.payload.capture_permissions.farm_wide, false);
    console.log('WP15-CACHE first=' + first.statusCode + ' next-entries=' + next.statusCode + ' next-catalog=' + catalog.statusCode);
    await writer.close();
  } finally {
    fs.rmSync(root, { recursive: true, force: true });
  }
}

run().catch(error => { console.error(error); process.exitCode = 1; });
