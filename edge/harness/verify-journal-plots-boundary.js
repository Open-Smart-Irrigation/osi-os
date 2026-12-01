'use strict';

const assert = require('node:assert/strict');
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');

const repo = path.resolve(__dirname, '../..');
const modules = path.join(repo, 'conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red');
const { Database } = require(path.join(modules, 'osi-db-helper'));
const journal = require(path.join(modules, 'osi-journal/api'));
const scenario = require('./scenarios/wp15-journal-plots.json');
assert.equal(process.versions.node, '20.18.3');

async function run() {
  const root = fs.mkdtempSync(path.join(os.tmpdir(), 'osi-plot-reads-'));
  const realNow = Date.now;
  try {
    const file = path.join(root, 'fixture.db');
    fs.copyFileSync(path.join(repo, 'database/farming.db'), file);
    const writer = new Database(file);
    for (const step of scenario.steps) if (step.sql) await writer.exec(step.sql);
    assert.equal((await writer.get('SELECT sqlite_version() AS version')).version, '3.44.2');
    assert.equal((await writer.get('PRAGMA journal_mode')).journal_mode, 'wal');
    const sql = fs.readFileSync(path.join(__dirname, 'fixtures/wp15-plots-projection-writer.sql'), 'utf8');
    let committed = false;
    class ObservedDatabase extends Database {
      async all(...args) {
        const rows = await super.all(...args);
        if (!committed && args[0].startsWith('SELECT p.*,s.layout_code')) {
          await writer.transaction(tx => tx.exec(sql));
          committed = true;
        }
        return rows;
      }
    }
    process.env.TZ = 'Pacific/Auckland';
    const instant = Date.parse('2026-05-31T12:30:00.000Z');
    Date.now = () => instant;
    const principal = {
      user_id: 5301,
      owner_user_uuid: '53010000-0000-4000-8000-000000000001',
      gateway_device_eui: '0016C001F1000001',
    };
    const reader = new ObservedDatabase(file);
    const trace = page => {
      const alpha = page.plots.find(p => p.plot_code === 'Alpha');
      assert.deepEqual(alpha.active_crop_cycles.map(cycle => cycle.seeded_on), ['2026-06-01', '2026-06-01', '2025-01-01']);
      return [alpha.settings.layout_code, alpha.active_crop_cycles[0].variety, alpha.zone_has_weather_source].join('/');
    };
    const first = trace(await journal.listPlots(reader, principal));
    assert(committed, 'writer was never called');
    const fresh = trace(await journal.listPlots(reader, principal));
    assert.equal(first, 'fixture-layout/after-change/false');
    assert.equal(fresh, 'changed-layout/after-change/false');
    const parts = new Intl.DateTimeFormat('en-CA', { year: 'numeric', month: '2-digit', day: '2-digit' })
      .formatToParts(new Date(instant));
    const byType = Object.fromEntries(parts.map(p => [p.type, p.value]));
    const day = [byType.year, byType.month, byType.day].join('-');
    console.log(`WP15-PLOTS-BOUNDARY local-day=${day} first=${first} fresh=${fresh}`);
  } finally {
    Date.now = realNow;
    fs.rmSync(root, { recursive: true, force: true });
  }
}

run().catch(error => { console.error(error); process.exitCode = 1; });
