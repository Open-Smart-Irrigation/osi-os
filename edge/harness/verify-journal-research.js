'use strict';

const assert = require('node:assert/strict');
const crypto = require('node:crypto');
const { EventEmitter } = require('node:events');
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');

const repo = path.resolve(__dirname, '../..');
const modules = path.join(repo, 'conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red');
const dbHelper = require.resolve(path.join(modules, 'osi-db-helper'));
const { Database } = require(dbHelper);
const journal = require(path.join(modules, 'osi-journal/api'));
const scope = require(path.join(modules, 'osi-scope-helper'));
const scenario = require('./scenarios/wp15-journal-csv.json');
const sha = bytes => crypto.createHash('sha256').update(bytes).digest('hex');
const json = value => JSON.stringify(value);
const output = process.argv[2];
const jsonWireOutput = process.argv[3];
const packageDir = process.argv[4];
assert(output, 'pass the output file');
assert.equal(process.versions.node, '20.18.3');

const stamp = {
  dataset_uuid:'51710000-0000-4000-8000-000000000001',
  export_uuid:'51710000-0000-4000-8000-000000000002',
  generated_at:'2026-07-12T09:00:00.000Z',
  edgeBuildVersion:'  fixture-version  ',
  edgeBuildCommit:' ',
};
const gateway = '0016C001F1000001';
const actor = number => '51010000-0000-4000-8000-' + String(number).padStart(12,'0');
const vectors = [
  { id:'legacy-all', scoped:false, actor:1, filters:{ limit:'0', cursor:'invalid', user_id:'5102', gateway_device_eui:'0016C001F1999999' } },
  { id:'scoped-all', scoped:true, actor:1, filters:{ cursor:'invalid', limit:'many' } },
  { id:'neighbor-legacy', scoped:false, actor:2, filters:{} },
  { id:'scoped-selected-neighbor', scoped:true, actor:1, filters:{
    plot_uuid:'51020000000040008000000000000003', status:' FINAL ', limit:'broken',
  } },
  { id:'filtered-owner-date', scoped:false, actor:1, filters:{
    station_code:'　Ｆ１　', occurred_from:'2026-06-02T00:30:00+02:00', status:'FINAL', limit:'2', cursor:'ignored',
  } },
  { id:'empty', scoped:true, actor:1, filters:{ entry_uuid:'51030000-0000-4000-8000-000000009999' } },
  { id:'other-gateway', scoped:true, actor:1, gateway:'0016C001F1999999', filters:{} },
  { id:'disabled-legacy', scoped:false, actor:3, filters:{} },
  { id:'disabled-scoped', scoped:true, actor:3, filters:{}, error:403 },
  { id:'filter-before-disabled', scoped:true, actor:3, filters:{ status:'broken' }, error:400 },
  { id:'legacy-hidden-plot', scoped:false, actor:1, filters:{ plot_uuid:'51020000-0000-4000-8000-000000000003' }, error:404 },
];

function members(zip) {
  const end = zip.length - 22;
  assert.equal(zip.readUInt32LE(end), 0x06054b50);
  let cursor = zip.readUInt32LE(end + 16);
  const memberCount = zip.readUInt16LE(end + 10);
  const result = new Map();
  for (let i = 0; i < memberCount; i++) {
    assert.equal(zip.readUInt32LE(cursor), 0x02014b50);
    assert.equal(zip.readUInt16LE(cursor + 10), 0);
    const length = zip.readUInt32LE(cursor + 24);
    const nameLength = zip.readUInt16LE(cursor + 28);
    const extra = zip.readUInt16LE(cursor + 30);
    const comment = zip.readUInt16LE(cursor + 32);
    const local = zip.readUInt32LE(cursor + 42);
    assert.equal(zip.readUInt32LE(local), 0x04034b50);
    const start = local + 30 + zip.readUInt16LE(local + 26) + zip.readUInt16LE(local + 28);
    const name = zip.subarray(cursor + 46, cursor + 46 + nameLength).toString('utf8');
    result.set(name, zip.subarray(start, start + length));
    cursor += 46 + nameLength + extra + comment;
  }
  return result;
}

const RealDate = Date;
const realUUID = crypto.randomUUID;
async function frozen(work, generated = stamp.generated_at) {
  let next = 0;
  const ids = [stamp.dataset_uuid, stamp.export_uuid];
  global.Date = class extends RealDate {
    constructor(...args) { super(...(args.length ? args : [generated])); }
    static now() { return RealDate.parse(generated); }
  };
  crypto.randomUUID = () => {
    assert(next < ids.length);
    return ids[next++];
  };
  try {
    return await work();
  } finally {
    global.Date = RealDate;
    crypto.randomUUID = realUUID;
  }
}

async function seed(file, Facade) {
  fs.copyFileSync(path.join(repo,'database/farming.db'), file);
  const db = new Facade(file);
  for (const step of scenario.steps) {
    if (step.id === 'seed-width-cases') break;
    if (step.sql) await db.exec(step.sql);
  }
  await db.exec(fs.readFileSync(path.join(__dirname,'fixtures/wp15-journal-research.sql'), 'utf8'));
  assert.equal((await db.get('SELECT sqlite_version() AS version')).version, '3.44.2');
  assert.equal((await db.get('PRAGMA journal_mode')).journal_mode, 'wal');
  return db;
}

async function packageWriterProof(scratch, principal, change) {
  delete require.cache[dbHelper];
  const db = await seed(path.join(scratch, 'zip-writer.db'), require(dbHelper).Database);
  const chunks = [];
  const sink = new EventEmitter();
  let writer;
  sink.write = chunk => {
    chunks.push(Buffer.from(chunk));
    if (chunks.length !== 1) return true;
    writer = db.transaction(tx => tx.exec(change)).then(
      () => sink.emit('drain'), error => sink.emit('error', error));
    return false;
  };
  sink.end = () => { sink.writableEnded = true; };
  await frozen(() => journal.exportResearchPackage(db, {}, principal, sink, stamp));
  await writer;
  assert(sink.writableEnded);
  const during = Buffer.concat(chunks);
  const fresh = await frozen(() => journal.exportResearchPackage(db, {}, principal, null, stamp));
  assert.deepEqual(during, fs.readFileSync(path.join(packageDir, 'legacy-all.zip')));
  assert.notDeepEqual(during, fresh);
  fs.writeFileSync(path.join(packageDir, 'writer-during.zip'), during);
  fs.writeFileSync(path.join(packageDir, 'writer-fresh.zip'), fresh);

  const entry = '51030000-0000-4000-8000-000000001001';
  await db.run('UPDATE journal_entries SET note=? WHERE entry_uuid=?', [' =' + '漢'.repeat(24000), entry]);
  const large = await frozen(
    () => journal.exportResearchPackage(db, { entry_uuid: entry }, principal, null, stamp),
    '2026-07-12T09:14:59.999Z');
  fs.writeFileSync(path.join(packageDir, 'large-row.zip'), large);
}

async function run() {
  const scratch = fs.mkdtempSync(path.join(os.tmpdir(), 'wp15-research-'));
  try {
    const file = path.join(scratch,'fixture.db');
    const db = await seed(file, Database);
    const jsonWireVectors = {};
    const wire = raw => ({ bytes: Buffer.byteLength(raw), sha256: sha(raw) });
    for (const vector of vectors) {
      const principal = {
        user_id: 5100 + vector.actor,
        owner_user_uuid: actor(vector.actor),
        gateway_device_eui: vector.gateway || gateway,
        scoped: vector.scoped,
        scope,
      };
      if (vector.error) {
        await assert.rejects(frozen(() => journal.exportJson(db, vector.filters, principal, null, stamp)),
          error => {
            const value = journal.errorResponse(error);
            assert.equal(value.statusCode, vector.error);
            vector.response = value.payload;
            return true;
          });
        await assert.rejects(frozen(() => journal.exportResearchPackage(db, vector.filters, principal, null, stamp)),
          error => journal.errorResponse(error).statusCode === vector.error);
        continue;
      }
      const raw = await frozen(() => journal.exportJson(db, vector.filters, principal, null, stamp));
      jsonWireVectors[vector.id] = wire(raw);
      const doc = JSON.parse(raw);
      const rawZip = await frozen(() => journal.exportResearchPackage(db, vector.filters, principal, null, stamp));
      if (packageDir) fs.writeFileSync(path.join(packageDir, vector.id + '.zip'), rawZip);
      const zip = members(rawZip);
      const manifest = JSON.parse(zip.get('manifest.json'));
      assert.equal(json(doc.research_metadata), json(manifest.research_metadata), vector.id);
      assert.deepEqual(doc.record_counts, manifest.record_counts);
      assert.equal(sha(json(doc.research_metadata)), doc.checksums.research_metadata_sha256);
      assert.equal(doc.checksums.research_metadata_sha256, manifest.checksums.research_metadata_sha256);
      assert.equal(sha(json(doc.entries)), doc.checksums.entries_sha256);
      for (const entry of doc.entries) {
        for (const field of ['owner_user_uuid','author_principal_uuid','author_label','voided_by_principal_uuid','user_id']) {
          assert(!Object.hasOwn(entry, field));
        }
      }
      const parsed = zip.get('records.ndjson').toString('utf8').trimEnd().split('\n').filter(Boolean).map(JSON.parse);
      const values = parsed.filter(row => row.record_type === 'value').map(row => row.data);
      const mappings = parsed.filter(row => row.record_type === 'vocab_mapping').map(row => row.data);
      assert.equal(sha(json(values)), doc.checksums.values_sha256);
      assert.deepEqual(doc.record_counts, {entries:doc.entries.length,values:values.length,vocab_mappings:mappings.length});
      for (const member of manifest.members) {
        assert.equal(sha(zip.get(member.name)), member.sha256);
      }
      if (vector.id === 'scoped-selected-neighbor') {
        assert.equal(doc.record_counts.entries, 1);
        assert(mappings.some(row => row.scheme_uri === 'urn:fixture:owner'));
        assert(!mappings.some(row => row.scheme_uri === 'urn:fixture:neighbor'));
      }
      assert(!mappings.some(row => row.scheme_uri === 'urn:fixture:archived'));
      Object.assign(vector, {
        counts: doc.record_counts,
        checksums: doc.checksums,
        mapping_sha256: sha(json(mappings)),
      });
    }
    assert.equal(vectors[0].counts.entries,55);
    assert.equal(vectors[1].counts.entries,58);
    const principal = { user_id:5101, owner_user_uuid:actor(1), gateway_device_eui:gateway };
    const change = fs.readFileSync(path.join(__dirname,'fixtures/wp15-research-writer.sql'), 'utf8');
    if (packageDir) await packageWriterProof(scratch, principal, change);
    const chunks = [];
    const sink = new EventEmitter();
    let writer;
    sink.write = chunk => {
      chunks.push(Buffer.from(chunk));
      if (chunks.length !== 1) return true;
      writer = db.transaction(tx => tx.exec(change)).then(
        () => sink.emit('drain'), error => sink.emit('error',error));
      return false;
    };
    sink.end = () => { sink.writableEnded = true; };
    await frozen(() => journal.exportJson(db, {}, principal, sink, stamp));
    await writer;
    assert(sink.writableEnded);
    const duringRaw = Buffer.concat(chunks);
    const freshRaw = await frozen(() => journal.exportJson(db, {}, principal, null, stamp));
    const during = JSON.parse(duringRaw);
    const fresh = JSON.parse(freshRaw);
    jsonWireVectors['writer-during'] = wire(duringRaw);
    jsonWireVectors['writer-fresh'] = wire(freshRaw);
    assert.deepEqual(during.checksums, vectors[0].checksums);
    assert.equal(fresh.record_counts.values, during.record_counts.values + 1);
    assert.equal(fresh.record_counts.vocab_mappings, during.record_counts.vocab_mappings + 1);
    assert(fresh.entries.some(row => row.note === 'committed-during-research'));
    const writerProof = { before:during.checksums, after:fresh.checksums, counts:fresh.record_counts };
    fs.writeFileSync(output, json({stamp,vectors,writerProof}) + '\n');
    if (jsonWireOutput) fs.writeFileSync(jsonWireOutput, JSON.stringify(jsonWireVectors, null, 2) + '\n');
    console.log('Journal research oracles: ' + vectors.length + ' JSON and package cases');
  } finally {
    fs.rmSync(scratch,{recursive:true,force:true});
  }
}

run().catch(error => { console.error(error); process.exitCode=1; });
