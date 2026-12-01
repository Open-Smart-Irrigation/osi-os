'use strict';

const assert = require('node:assert/strict');
const crypto = require('node:crypto');
const { EventEmitter } = require('node:events');
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');

const repo = path.resolve(__dirname, '../..');
const modules = path.join(repo, 'conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red');
const { Database } = require(path.join(modules, 'osi-db-helper'));
const { exportWideCsv } = require(path.join(modules, 'osi-journal/api'));
const scenario = require('./scenarios/wp15-journal-csv.json');
const sha = data => crypto.createHash('sha256').update(data).digest('hex');
assert.equal(process.versions.node, '20.18.3');

async function run() {
  const scratch = fs.mkdtempSync(path.join(os.tmpdir(), 'wp15-csv-snapshot-'));
  try {
    const file = path.join(scratch, 'fixture.db');
    fs.copyFileSync(path.join(repo, 'database/farming.db'), file);
    const db = new Database(file);
    for (const step of scenario.steps) {
      if (step.id === 'seed-width-cases') break;
      if (step.sql) await db.exec(step.sql);
    }
    assert.equal((await db.get('SELECT sqlite_version() AS version')).version, '3.44.2');
    const principal = { user_id: 5101, owner_user_uuid: '51010000-0000-4000-8000-000000000001',
      gateway_device_eui: '0016C001F1000001' };
    const sql = fs.readFileSync(path.join(__dirname, 'fixtures/wp15-csv-snapshot-writer.sql'), 'utf8');
    const chunks = [];
    let committed = false;
    const sink = new EventEmitter();
    let writer;
    sink.write = data => {
      chunks.push(Buffer.from(data));
      if (chunks.length !== 1) return true;
      writer = db.transaction(tx => tx.exec(sql)).then(() => {
        committed = true;
        sink.emit('drain');
      }, error => sink.emit('error', error));
      return false;
    };
    sink.end = () => { sink.writableEnded = true; };
    await exportWideCsv(db, {}, principal, sink);
    await writer;
    assert(committed && sink.writableEnded);
    const old = Buffer.concat(chunks).toString('utf8');
    const fresh = await exportWideCsv(db, {}, principal);
    for (const marker of ['committed-during-export','new-column-cell','value.9.attr.observation_text.status']) {
      assert(!old.includes(marker) && fresh.includes(marker), marker);
    }

    const broken = new EventEmitter();
    broken.write = () => {
      queueMicrotask(() => broken.emit('close'));
      return false;
    };
    await assert.rejects(exportWideCsv(db, {}, principal, broken), { code:'client_aborted', statusCode:499 });
    assert.equal(broken.listenerCount('drain'), 0);
    const checkpoint = await db.get('PRAGMA wal_checkpoint(TRUNCATE)');
    assert.equal(checkpoint.busy, 0);
    console.log('WP15-CSV-SNAPSHOT old=' + sha(old) + ' fresh=' + sha(fresh));
    console.log('WP15-CSV-CLOSE snapshot released');
  } finally {
    fs.rmSync(scratch, { recursive: true, force: true });
  }
}

run().catch(error => { console.error(error); process.exitCode = 1; });
