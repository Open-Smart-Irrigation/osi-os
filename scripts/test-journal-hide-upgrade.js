#!/usr/bin/env node
'use strict';

// EB17 populated-data upgrade proof (plan: EB17-4DEC-INTERFACE.md U1-U4 and
// EB17-4DEC-PROOF-ADDENDUM.md). The release gate hides every 0.9 Journal user
// entry and changes no stored Journal data, no stored preference and no machine
// path. This file proves that on one synthetic, populated database:
//
//   1. the PRIOR tree (the pinned main before EB17) writes the fixture;
//   2. the CANDIDATE tree (this checkout) opens the same file;
//   3. named rows, attachments and preferences are byte-identical (hashes);
//   4. a database backup plus a copy of the owned media restores to the same
//      state, and the retained module-level exporters give the same bytes;
//   5. every user HTTP route answers the uniform disabled response, after the
//      401/503 controls and with no database open;
//   6. valid inbound commands behave exactly as on the prior tree, in a
//      separate phase so their legitimate writes cannot explain a difference
//      in phases 3-5.
//
// Run:  OSI_EB17_PRIOR_ROOT=<dir holding the prior conf/, database/ tree> \
//         node scripts/test-journal-hide-upgrade.js
// The prior tree is a plain extract of the pinned base:
//   git archive <prior-sha> conf/full_raspberrypi_bcm27xx_bcm2712 database | tar -x -C <dir>
// Without OSI_EB17_PRIOR_ROOT every test here skips, and says so.
//
// FAIL-FIRST: with the prior tree and the candidate both on main, the retention,
// backup, export, inbound and rollback tests pass (the controls) and the
// hidden-route and settings-surface tests fail. NOT RUN when authored.

const assert = require('node:assert/strict');
const crypto = require('node:crypto');
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');
const test = require('node:test');
const { mock } = test;
const sqlite = require('node:sqlite');
const { DatabaseSync } = sqlite;

const CANDIDATE_ROOT = path.resolve(__dirname, '..');
const PRIOR_ROOT = process.env.OSI_EB17_PRIOR_ROOT
  ? path.resolve(process.env.OSI_EB17_PRIOR_ROOT)
  : null;
const NODE_RED = 'conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red';
const SKIP = PRIOR_ROOT ? false : 'OSI_EB17_PRIOR_ROOT is not set: no prior tree to compare against';

const FROZEN_NOW = Date.parse('2026-07-13T12:00:00.000Z');
const SECRET = 'eb17-upgrade-secret';
const OWNER_UUID = 'aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa';
const ACTOR_UUID = 'bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb';
const ZONE_UUID = '44444444-4444-4444-8444-444444444444';
const SEASON_UUID = '55555555-5555-4555-8555-555555555555';
const PLOT_UUID = '33333333-3333-4333-8333-333333333333';
const SECOND_PLOT_UUID = '66666666-6666-4666-8666-666666666666';
const LOGICAL_COMMAND_UUID = '11111111-1111-4111-8111-111111111111';
const INBOUND_ENTRY_UUID = '22222222-2222-4222-8222-222222222222';
const GATEWAY_EUI = 'AABBCCDDEEFF0003';
const WORKSPACE_UUID = '90000000-0000-4000-8000-000000000001';
const PREFERENCE_VARIANTS = ['absent', '1', '0'];
const EXPORT_BUILD = { edgeBuildVersion: '2026.12-eb17', edgeBuildCommit: '0123456789abcdef0123456789abcdef01234567' };

// Every user route shape the flows expose (17 http-in nodes), plus unknown paths.
const FIXTURE_UUID = '74000000-0000-4000-8000-0000000000aa';
const ROUTES = [
  ['GET', '/api/journal/catalog'],
  ['GET', '/api/journal/entries'],
  ['POST', '/api/journal/entries'],
  ['PUT', '/api/journal/entries/:uuid'],
  ['POST', '/api/journal/entries/:uuid/void'],
  ['POST', '/api/journal/custom-vocab'],
  ['PUT', '/api/journal/custom-vocab/:uuid'],
  ['GET', '/api/journal/plots'],
  ['POST', '/api/journal/plots'],
  ['PUT', '/api/journal/plots/:uuid'],
  ['GET', '/api/journal/plot-groups'],
  ['POST', '/api/journal/plot-groups'],
  ['PUT', '/api/journal/plot-groups/:uuid'],
  ['GET', '/api/journal/export.csv'],
  ['GET', '/api/journal/export.package'],
  ['GET', '/api/journal/export.json'],
  ['GET', '/api/journal/export.adapt.json'],
  ['GET', '/api/journal/no-such-endpoint'],
  ['POST', '/api/journal/no-such-endpoint'],
];

const TEMP_ROOT = fs.mkdtempSync(path.join(os.tmpdir(), 'osi-eb17-upgrade-'));
test.after(() => { fs.rmSync(TEMP_ROOT, { recursive: true, force: true }); });

let treeCounter = 0;
function loadTree(root) {
  const nodeRed = path.join(root, NODE_RED);
  treeCounter += 1;
  return {
    root,
    journal: require(path.join(nodeRed, 'osi-journal')),
    settings: require(path.join(nodeRed, 'osi-system-settings', 'api')),
    defaults: require(path.join(nodeRed, 'osi-module-defaults')),
    replication: require(path.join(nodeRed, 'osi-journal-replication')),
    seed: fs.readFileSync(path.join(root, 'database', 'seed-blank.sql'), 'utf8'),
  };
}

// ---------------------------------------------------------------- database

class FileDb {
  constructor(file, options) {
    const config = options || {};
    this.filename = file;
    this.counter = config.counter || null;
    this.native = new DatabaseSync(file);
    if (config.seed) this.native.exec(config.seed);
  }

  prepare(sql) {
    if (this.counter) this.counter.statements += 1;
    return this.native.prepare(sql);
  }

  get(sql, params) { return Promise.resolve(this.prepare(sql).get(...(params || []))); }
  all(sql, params) { return Promise.resolve(this.prepare(sql).all(...(params || []))); }
  run(sql, params) { return Promise.resolve(this.prepare(sql).run(...(params || []))); }
  exec(sql) { if (this.counter) this.counter.statements += 1; return this.native.exec(sql); }

  async transaction(executor) {
    this.exec('BEGIN IMMEDIATE');
    try {
      const result = await executor(this);
      this.exec('COMMIT');
      return result;
    } catch (error) {
      this.exec('ROLLBACK');
      throw error;
    }
  }

  async readSnapshot(executor) {
    return executor({
      prepare: this.prepare.bind(this),
      get: this.get.bind(this),
      all: this.all.bind(this),
      run: this.run.bind(this),
      exec: this.exec.bind(this),
    });
  }

  // The request handlers open and close their own connection per request, as
  // osi-db-helper does; closing here really closes it.
  close(callback) {
    try { this.native.close(); } catch (_) { /* already closed */ }
    if (callback) queueMicrotask(() => callback(null));
  }
}

// A Database class for the handlers: a fresh connection per construction, with
// every open and prepared statement counted.
function databaseClass(file, counter) {
  return class CountingDatabase {
    constructor() {
      counter.opens += 1;
      return new FileDb(file, { counter });
    }
  };
}

function newCounter() { return { opens: 0, statements: 0 }; }

// ------------------------------------------------------------ fixture data

function principal() {
  return {
    user_id: 1,
    owner_user_uuid: OWNER_UUID,
    author_principal_uuid: OWNER_UUID,
    author_label: 'field-user',
    gateway_device_eui: GATEWAY_EUI,
    origin: 'edge-ui',
  };
}

function plotInput(uuid, code) {
  return {
    plot_uuid: uuid, base_sync_version: 0, plot_code: code, name: code, zone_uuid: null,
    station_code: null, crop_hint: null, area_m2: 100, active: 1, layout_code: 'open_field', layout_version: 1,
  };
}

function entryInput(uuid, plotUuid, localTime, overrides) {
  return Object.assign({
    entry_uuid: uuid, base_sync_version: 0, status: 'final', plot_uuid: plotUuid,
    activity_code: 'irrigation', template_code: 'farmer_quick', template_version: 1,
    layout_code: 'open_field', layout_version: 1, occurred_start_local: localTime,
    occurred_timezone: 'Europe/Zurich',
    values: [{ attribute_code: 'attr.irrigation_depth', group_index: 0, value: 12, unit_code: 'unit.mm_water', value_status: 'observed' }],
    note: 'Irrigation',
  }, overrides || {});
}

// A zone-less plot has no covering season, so each entry names its crop (as scripts/test-journal-api.js does).
const CROP = { season_crop: 'barley' };

function customVocabInput(uuid) {
  return {
    custom_field_uuid: uuid, base_sync_version: 0, kind: 'activity', parent_code: null, value_type: null,
    quantity_kind: null, basis: null, default_unit_code: null, labels: { en: 'Fixture term' },
    icon_key: null, constraints: {}, active: 1, sort_order: 0, mappings: [],
  };
}

function uuidN(n) { return '74000000-0000-4000-8000-' + String(n).padStart(12, '0'); }

function photoBytes(seed) {
  const unit = crypto.createHash('sha256').update('eb17-fixture-' + seed).digest();
  return Buffer.concat(Array.from({ length: 128 }, () => unit));
}

function sha256(buffer) { return crypto.createHash('sha256').update(buffer).digest('hex'); }

// U1: write the populated fixture with the PRIOR tree's own write paths. The
// two attachment rows, the edge mutation, the cursor and the authority row have
// no module writer, so they are inserted directly.
async function populate(prior, file, mediaRoot, variant) {
  const db = new FileDb(file, { seed: prior.seed });
  const raw = db.native;
  try {
    raw.prepare('INSERT INTO users(id,username,password_hash,created_at,user_uuid) VALUES (?,?,?,?,?)')
      .run(1, 'field-user', 'unused', '2026-07-12T00:00:00.000Z', OWNER_UUID);
    raw.prepare('INSERT INTO irrigation_zones(id,name,user_id,timezone,zone_uuid,gateway_device_eui) VALUES (?,?,?,?,?,?)')
      .run(1, 'North field', 1, 'Europe/Zurich', ZONE_UUID, GATEWAY_EUI);
    raw.prepare('INSERT INTO zone_seasons(zone_id,season_uuid,name,starts_on,ends_on,crop_type,variety) VALUES (?,?,?,?,?,?,?)')
      .run(1, SEASON_UUID, 'Barley 2026', '2026-01-01', '2026-12-31', 'barley', 'Golden');
    // The zone-linked plot that the inbound phase's commands reference.
    raw.prepare('INSERT INTO journal_plots(plot_uuid,plot_code,name,zone_uuid,gateway_device_eui,owner_user_uuid) VALUES (?,?,?,?,?,?)')
      .run(PLOT_UUID, 'north-field', 'North field', ZONE_UUID, GATEWAY_EUI, OWNER_UUID);
    raw.prepare('INSERT INTO journal_plot_settings(plot_uuid,layout_code,updated_at,updated_by_principal_uuid) VALUES (?,?,?,?)')
      .run(PLOT_UUID, 'open_field', '2026-07-12T00:00:00.000Z', ACTOR_UUID);

    const journal = prior.journal;
    const who = principal();
    const plotB = uuidN(1);
    await journal.upsertPlot(db, plotInput(plotB, 'fixture-plot-b'), who);
    await journal.upsertPlotGroup(db, {
      group_uuid: uuidN(2), base_sync_version: 0, label: 'Fixture group', resolved: false, members: [plotB],
    }, who);
    await journal.upsertCustomVocab(db, customVocabInput(uuidN(3)), who);
    // Two finals (one voided later) and one draft.
    await journal.saveEntry(db, entryInput(uuidN(10), plotB, '2026-07-13T08:00:00', CROP), who, { mode: 'create' });
    // The duplicate guard refuses a second final for the same plot and activity within one hour (inclusive),
    // whatever its values: the second final is three hours after the first.
    await journal.saveEntry(db, entryInput(uuidN(11), plotB, '2026-07-13T11:00:00', Object.assign({
      values: [{ attribute_code: 'attr.irrigation_depth', group_index: 0, value: 15, unit_code: 'unit.mm_water', value_status: 'observed' }],
    }, CROP)), who, { mode: 'create' });
    await journal.saveEntry(db, entryInput(uuidN(12), plotB, '2026-07-13T10:00:00', Object.assign({ status: 'draft' }, CROP)), who, { mode: 'create' });
    await journal.voidEntry(db, uuidN(11), { base_sync_version: 1, reason: 'fixture void' }, who);

    // Attachments: one local photo and one verified cloud replica, each with a real file.
    fs.mkdirSync(path.join(mediaRoot, 'att'), { recursive: true });
    fs.mkdirSync(path.join(mediaRoot, 'cache'), { recursive: true });
    const local = photoBytes('local');
    fs.writeFileSync(path.join(mediaRoot, 'att', 'row.jpg'), local);
    raw.prepare(
      'INSERT INTO journal_attachments(attachment_uuid,entry_uuid,kind,original_filename,mime,size_bytes,sha256,local_relpath,transfer_state,captured_at,sync_version,created_at,deleted_at) ' +
      "VALUES (?,?,'photo',?,?,?,?,?,'local_only',?,0,?,NULL)"
    ).run(uuidN(20), uuidN(10), 'row.jpg', 'image/jpeg', local.length, sha256(local), 'att/row.jpg',
      '2026-07-13T08:01:00.000Z', '2026-07-13T08:01:00.000Z');
    const cached = photoBytes('cache');
    const cachedPath = path.join(mediaRoot, 'cache', 'replica.bin');
    fs.writeFileSync(cachedPath, cached);
    raw.prepare(
      'INSERT INTO journal_attachment_replicas(attachment_uuid,workspace_uuid,entry_uuid,entry_revision_uuid,source,content_role,parent_disposition,original_filename,mime,size_bytes,sha256,sync_version,descriptor_state,replica_status,cloud_registration_state,verified_sha256,verified_at,received_bytes,pinned,created_at,updated_at) ' +
      "VALUES (?,?,?,?,'cloud','photo','canonical',?,?,?,?,1,'ready','verified','registered',?,?,?,0,?,?)"
    ).run(uuidN(21), WORKSPACE_UUID, uuidN(10), uuidN(30), 'replica.jpg', 'image/jpeg', cached.length, sha256(cached),
      sha256(cached), '2026-07-13T08:02:00.000Z', cached.length, '2026-07-13T08:02:00.000Z', '2026-07-13T08:02:00.000Z');
    raw.prepare(
      'INSERT INTO journal_media_files(media_uuid,attachment_uuid,workspace_uuid,parent_revision_uuid,local_path,sha256,size_bytes,received_bytes,replica_status,last_accessed_at,created_at,updated_at) ' +
      "VALUES (?,?,?,?,?,?,?,?,'verified',?,?,?)"
    ).run(uuidN(22), uuidN(21), WORKSPACE_UUID, uuidN(30), cachedPath, sha256(cached), cached.length, cached.length,
      '2026-07-13T08:02:00.000Z', '2026-07-13T08:02:00.000Z', '2026-07-13T08:02:00.000Z');

    raw.prepare(
      'INSERT INTO journal_edge_mutations(mutation_uuid,workspace_uuid,operation,resource_uuid,base_version,payload_json,payload_sha256,status,attempts,recorded_at,created_at,updated_at) ' +
      "VALUES (?,?,'ENTRY_CREATE',?,0,?,?,'pending',0,?,?,?)"
    ).run(uuidN(40), WORKSPACE_UUID, uuidN(10), '{"fixture":true}', sha256(Buffer.from('{"fixture":true}')),
      '2026-07-13T08:03:00.000Z', '2026-07-13T08:03:00.000Z', '2026-07-13T08:03:00.000Z');
    raw.prepare('INSERT INTO journal_replication_cursor(workspace_uuid,sequence,payload_sha256,updated_at) VALUES (?,?,?,?)')
      .run(WORKSPACE_UUID, '12', sha256(Buffer.from('cursor')), '2026-07-13T08:04:00.000Z');
    raw.prepare("INSERT INTO journal_authority_state(workspace_uuid,gateway_device_eui,authority_state,updated_at) VALUES (?,?,'legacy',?)")
      .run(WORKSPACE_UUID, GATEWAY_EUI, '2026-07-13T08:05:00.000Z');

    // Preferences: the stored opt-in variants.
    raw.prepare('INSERT INTO app_settings(key,value,updated_at) VALUES (?,?,?)')
      .run('gateway_timezone', 'Europe/Zurich', '2026-07-13T00:00:00.000Z');
    if (variant !== 'absent') {
      raw.prepare('INSERT INTO app_settings(key,value,updated_at) VALUES (?,?,?)')
        .run('journal_module_enabled', variant, '2026-07-13T00:00:01.000Z');
    }
  } finally {
    db.close();
  }
}

// ---------------------------------------------------------------- snapshots

function canonical(value) {
  return JSON.stringify(value, (key, item) => {
    if (typeof item === 'bigint') return item.toString();
    if (Buffer.isBuffer(item) || item instanceof Uint8Array) return { hex: Buffer.from(item).toString('hex') };
    if (item && typeof item === 'object' && !Array.isArray(item)) {
      return Object.keys(item).sort().reduce((sorted, name) => { sorted[name] = item[name]; return sorted; }, {});
    }
    return item;
  });
}

const OTHER_TABLES = ['app_settings', 'sync_outbox', 'applied_commands', 'command_ack_outbox'];

// U2: every journal table, plus the preference and inbound-effect tables, as
// per-row SHA-256 hashes; the journal schema; and every media file by bytes.
function snapshot(file, mediaRoot) {
  const raw = new DatabaseSync(file, { readOnly: true });
  try {
    const names = raw.prepare("SELECT name FROM sqlite_master WHERE type='table' AND name LIKE 'journal\\_%' ESCAPE '\\' ORDER BY name")
      .all().map((row) => row.name).concat(OTHER_TABLES);
    const tables = {};
    for (const name of names) {
      const exists = raw.prepare("SELECT 1 AS present FROM sqlite_master WHERE type='table' AND name=?").get(name);
      if (!exists) { tables[name] = { count: 0, rows: new Map() }; continue; }
      const rows = raw.prepare('SELECT * FROM "' + name + '"').all();
      const hashes = new Map();
      for (const row of rows) {
        const hash = sha256(Buffer.from(canonical(row)));
        hashes.set(hash, (hashes.get(hash) ?? 0) + 1);
      }
      tables[name] = { count: rows.length, rows: hashes };
    }
    const schema = sha256(Buffer.from(canonical(raw.prepare(
      "SELECT type,name,tbl_name,sql FROM sqlite_master WHERE name LIKE 'journal%' OR tbl_name LIKE 'journal%' ORDER BY type,name"
    ).all())));
    const integrity = raw.prepare('PRAGMA integrity_check').all().map((row) => row.integrity_check);
    const media = {};
    for (const rel of walk(mediaRoot)) {
      const bytes = fs.readFileSync(path.join(mediaRoot, rel));
      media[rel] = { size: bytes.length, sha256: sha256(bytes) };
    }
    return { tables, schema, integrity, media };
  } finally {
    raw.close();
  }
}

function walk(root, rel) {
  const base = rel ? path.join(root, rel) : root;
  const out = [];
  if (!fs.existsSync(base)) return out;
  for (const entry of fs.readdirSync(base, { withFileTypes: true }).sort((a, b) => a.name.localeCompare(b.name))) {
    const next = rel ? path.join(rel, entry.name) : entry.name;
    if (entry.isDirectory()) out.push(...walk(root, next));
    else out.push(next);
  }
  return out;
}

// Differences as strings. `allowAdded` lists tables whose new rows are legitimate
// (phase 6 only); a changed or removed pre-existing row is never allowed.
function diff(before, after, allowAdded) {
  const problems = [];
  const allowed = new Set(allowAdded || []);
  for (const name of Object.keys(before.tables)) {
    const earlier = before.tables[name].rows;
    const later = after.tables[name].rows;
    for (const [hash, count] of earlier) {
      if ((later.get(hash) ?? 0) < count) problems.push(name + ': a pre-existing row changed or vanished');
    }
    if (!allowed.has(name)) {
      let added = 0;
      for (const [hash, count] of later) added += Math.max(0, count - (earlier.get(hash) ?? 0));
      if (added) problems.push(name + ': ' + added + ' unexpected new row(s)');
    }
  }
  if (before.schema !== after.schema) problems.push('journal schema changed');
  if (canonical(before.media) !== canonical(after.media)) problems.push('media files differ');
  if (after.integrity.join() !== 'ok') problems.push('integrity_check: ' + after.integrity.join());
  return problems;
}

function sameSnapshot(a, b) {
  return diff(a, b, Object.keys(b.tables)).concat(diff(b, a, Object.keys(a.tables)));
}

// ------------------------------------------------------------------ helpers

function token(secret, payload) {
  const body = Buffer.from(JSON.stringify(payload)).toString('base64url');
  return body + '.' + crypto.createHmac('sha256', secret).update(body).digest('base64url');
}

function bearer(userId, username) {
  return 'Bearer ' + token(SECRET, { userId, username, exp: Date.now() + 60_000 });
}

// Clock and ids are frozen so two runs of the same code on the same data are comparable: the exporters embed
// random dataset and export ids, and every outbox event carries a random id. Each compared pair of runs gets
// the same uuidBase; a different phase gets its own base so ids never collide inside one database.
async function frozen(fn, uuidBase) {
  mock.timers.enable({ apis: ['Date'], now: FROZEN_NOW });
  let counter = uuidBase || 0;
  const ids = mock.method(crypto, 'randomUUID', () => '80000000-0000-4000-8000-' + String(++counter).padStart(12, '0'));
  try { return await fn(); } finally { ids.mock.restore(); mock.timers.reset(); }
}

async function fixtureFor(prior, variant) {
  const dir = fs.mkdtempSync(path.join(TEMP_ROOT, 'fx-'));
  const file = path.join(dir, 'farming.db');
  const mediaRoot = path.join(dir, 'media');
  await frozen(() => populate(prior, file, mediaRoot, variant), 1000);
  return { dir, file, mediaRoot, before: snapshot(file, mediaRoot) };
}

function copyFixture(fixture) {
  const dir = fs.mkdtempSync(path.join(TEMP_ROOT, 'cp-'));
  const file = path.join(dir, 'farming.db');
  fs.copyFileSync(fixture.file, file);
  const mediaRoot = path.join(dir, 'media');
  fs.cpSync(fixture.mediaRoot, mediaRoot, { recursive: true });
  // The media rows hold absolute paths; a copy keeps the same layout by rewriting
  // nothing: the file under the copy is found by its relative path in the inventory.
  return { dir, file, mediaRoot };
}

function settingsGet(tree, file) {
  const counter = newCounter();
  return tree.settings.handleHttpRequest({
    msg: { req: { method: 'GET', headers: { authorization: bearer(1, 'field-user') } } },
    Database: databaseClass(file, counter),
    environment: { authTokenSecret: SECRET, dbPath: file },
    warn: () => {},
  });
}

function settingsPut(tree, file, body) {
  const counter = newCounter();
  return tree.settings.handleHttpRequest({
    msg: { req: { method: 'PUT', headers: { authorization: bearer(1, 'field-user') } }, payload: body },
    Database: databaseClass(file, counter),
    environment: { authTokenSecret: SECRET, dbPath: file },
    warn: () => {},
  });
}

function journalRequest(tree, file, counter, route, authorization, authTokenSecret = SECRET) {
  const [method, template] = route;
  const requestPath = template.replace(':uuid', FIXTURE_UUID);
  return tree.journal.handleHttpRequest({
    msg: { req: { method, path: requestPath, headers: { authorization }, body: {}, query: {}, params: { uuid: FIXTURE_UUID } } },
    Database: databaseClass(file, counter),
    environment: {
      authTokenSecret,
      readFile: () => '',
      deviceEui: GATEWAY_EUI,
      deviceEuiConfidence: 'authoritative',
    },
  });
}

function rawPreference(tree, variant) {
  if (variant === 'absent') return tree.defaults.MODULE_DEFAULTS.journalModuleEnabled;
  return variant === '1';
}

// Use the command-path fixtures' wire shapes. The void targets the entry
// created in this phase, so none of the checkpoint's rows need to change.
function inboundEnvelopes(journal) {
  const entry = {
    contract_version: 1, entry_uuid: INBOUND_ENTRY_UUID, base_sync_version: 0, owner_user_uuid: OWNER_UUID,
    author_principal_uuid: ACTOR_UUID, author_label: 'Cloud researcher', plot_uuid: PLOT_UUID, zone_uuid: ZONE_UUID,
    device_eui: null, season_uuid: SEASON_UUID, season_crop: 'barley', season_variety: 'Golden', campaign_uuid: null,
    protocol_code: null, protocol_version: null, observation_unit_code: null, pass_uuid: null, batch_uuid: null,
    activity_code: 'irrigation', template_code: 'farmer_quick', template_version: 1, layout_code: 'open_field',
    layout_version: 1, catalog_version: 1, occurred_start: '2026-07-12T07:30:00.000Z', occurred_end: null,
    occurred_timezone: 'Europe/Zurich', occurred_utc_offset_minutes: 120, recorded_at: '2000-01-01T00:00:00.000Z',
    origin: 'cloud-ui', status: 'final', voided_at: null, voided_by_principal_uuid: null, void_reason: null,
    note: 'Morning irrigation', context_json: '{"untrusted":true}', sync_version: 99, gateway_device_eui: GATEWAY_EUI,
    created_at: '2000-01-01T00:00:00.000Z', updated_at: '2000-01-01T00:00:00.000Z', deleted_at: null,
    values: [{
      attribute_code: 'attr.irrigation_depth', group_index: 0, value_status: 'observed', value_num: 12, value_text: null,
      unit_code: 'unit.mm_water', entered_value_num: 12, entered_unit_code: 'unit.mm_water',
    }],
  };
  const trusted = (type, effectKey, body) => Object.assign({
    command_id: LOGICAL_COMMAND_UUID, command_type: type, owner_user_uuid: OWNER_UUID,
    author_principal_uuid: ACTOR_UUID, author_label: 'Cloud researcher', effect_key: effectKey,
  }, body);
  const plot = {
    contract_version: 1, plot_uuid: SECOND_PLOT_UUID, owner_user_uuid: OWNER_UUID, base_sync_version: 0,
    plot_code: 'south-field', name: 'South field', zone_uuid: null, station_code: null, crop_hint: 'barley',
    area_m2: 250, active: 1, sync_version: 99, gateway_device_eui: GATEWAY_EUI, created_at: '2000-01-01T00:00:00.000Z',
    updated_at: '2000-01-01T00:00:00.000Z', deleted_at: null,
    settings: { layout_code: 'open_field', updated_at: '2000-01-01T00:00:00.000Z', updated_by_principal_uuid: ACTOR_UUID, sync_version: 99 },
  };
  const envelope = (commandId, commandType, effectKey, body) => ({
    commandId, commandType, payload: trusted(commandType, effectKey, body),
  });
  const batchUuid = uuidN(50);
  const batch = envelope(103, 'UPSERT_JOURNAL_ENTRY_BATCH', 'journal_entry_batch:' + batchUuid + ':0', {
    contract_version: 1, batch_uuid: batchUuid, base_sync_version: 0,
    shared: {
      activity_code: entry.activity_code, template_code: entry.template_code, template_version: entry.template_version,
      layout_code: entry.layout_code, layout_version: entry.layout_version, catalog_version: entry.catalog_version,
      occurred_start: '2026-07-12T11:30:00.000Z', occurred_end: null,
      occurred_timezone: entry.occurred_timezone, occurred_utc_offset_minutes: entry.occurred_utc_offset_minutes,
      season_crop: entry.season_crop, season_variety: entry.season_variety, note: entry.note, values: entry.values,
    },
    members: [{ entry_uuid: uuidN(51), base_sync_version: 0, plot_uuid: PLOT_UUID, cycle_uuid: null, cycle_action: null }],
  });
  batch.payload.submitted_intent_hash = journal.submittedIntentHash(batch.commandType, batch.payload);
  const vocabularyUuid = uuidN(52);
  const groupUuid = uuidN(53);
  return [
    envelope(101, 'UPSERT_JOURNAL_ENTRY', 'journal_entry:' + INBOUND_ENTRY_UUID + ':0', { entry }),
    envelope(102, 'UPSERT_JOURNAL_PLOT', 'journal_plot:' + SECOND_PLOT_UUID + ':0', { plot }),
    batch,
    envelope(104, 'VOID_JOURNAL_ENTRY', 'journal_entry:' + INBOUND_ENTRY_UUID + ':1', {
      entry_uuid: INBOUND_ENTRY_UUID, base_sync_version: 1, reason: 'Fixture void',
    }),
    envelope(105, 'UPSERT_JOURNAL_CUSTOM_VOCAB', 'journal_vocab:' + vocabularyUuid + ':0', {
      custom_vocab: {
        contract_version: 1, base_sync_version: 0, custom_field_uuid: vocabularyUuid,
        code: 'custom.' + vocabularyUuid, kind: 'activity', owner_user_uuid: OWNER_UUID, scope: 'custom',
        gateway_device_eui: GATEWAY_EUI, labels_json: '{"en":"Cloud fixture term"}',
        active: 1, sort_order: 0, mappings: [],
      },
    }),
    envelope(106, 'UPSERT_JOURNAL_PLOT_GROUP', 'journal_plot_group:' + groupUuid + ':0', {
      plot_group: {
        contract_version: 1, base_sync_version: 0, group_uuid: groupUuid, owner_user_uuid: OWNER_UUID,
        label: 'Cloud fixture group', gateway_device_eui: GATEWAY_EUI, created_by_principal_uuid: ACTOR_UUID,
        members: [PLOT_UUID],
      },
    }),
  ];
}

const EXPORT_SELECTION = { status: 'final' };

async function exportBytes(tree, file) {
  const db = new FileDb(file);
  try {
    const who = principal();
    const csv = await tree.journal.exportWideCsv(db, EXPORT_SELECTION, who);
    const json = await tree.journal.exportJson(db, EXPORT_SELECTION, who, null, EXPORT_BUILD);
    const zip = await tree.journal.exportResearchPackage(db, EXPORT_SELECTION, who, null, EXPORT_BUILD);
    return { csv: sha256(Buffer.from(csv)), json: sha256(Buffer.from(json)), zip: sha256(Buffer.from(zip)) };
  } finally {
    db.close();
  }
}

async function backupTo(sourceFile, targetFile) {
  const source = new DatabaseSync(sourceFile);
  try {
    if (typeof sqlite.backup === 'function') await sqlite.backup(source, targetFile);
    else source.exec("VACUUM INTO '" + targetFile.replace(/'/g, "''") + "'");
  } finally {
    source.close();
  }
}

// ------------------------------------------------------------------- tests

const prior = PRIOR_ROOT ? loadTree(PRIOR_ROOT) : null;
const candidate = PRIOR_ROOT ? loadTree(CANDIDATE_ROOT) : null;

test('the prior and candidate trees are different checkouts of the same schema', { skip: SKIP }, () => {
  assert.notEqual(PRIOR_ROOT, CANDIDATE_ROOT, 'the prior tree must not be this checkout');
  assert.equal(candidate.seed, prior.seed, 'EB17 changes no schema and no seed');
});

for (const variant of PREFERENCE_VARIANTS) {
  test('preference ' + variant + ': upgrade keeps rows, attachments and preferences exact', { skip: SKIP }, async () => {
    const fixture = await fixtureFor(prior, variant);
    // Read-only candidate work only: the settings read. Nothing writes.
    const settings = await frozen(() => settingsGet(candidate, fixture.file));
    assert.equal(settings.statusCode, 200);
    const afterRead = snapshot(fixture.file, fixture.mediaRoot);
    assert.deepEqual(diff(fixture.before, afterRead, []), [], 'upgrade must leave every named row, hash, file and preference exact');
    assert.deepEqual(sameSnapshot(fixture.before, afterRead), []);
    assert.ok(fixture.before.tables.journal_entries.count >= 3, 'fixture sanity: two finals (one voided) and a draft');
    assert.equal(fixture.before.tables.journal_attachments.count, 1);
    assert.equal(Object.keys(fixture.before.media).length, 2, 'fixture sanity: two owned media files');
  });

  test('preference ' + variant + ': settings keep the raw preference and report the hidden surface', { skip: SKIP }, async () => {
    const fixture = await fixtureFor(prior, variant);
    const settings = await frozen(() => settingsGet(candidate, fixture.file));
    assert.equal(settings.payload.journalModuleEnabled, rawPreference(candidate, variant),
      'journalModuleEnabled keeps reporting the stored preference, true stays true');
    assert.equal(settings.payload.journalUserSurface, false,
      'every 0.9 user entry is hidden, including for a stored true');
  });

  test('preference ' + variant + ': the settings write stays preference-only', { skip: SKIP }, async () => {
    const fixture = await fixtureFor(prior, variant);
    const copy = copyFixture(fixture);
    for (const value of [true, false]) {
      const put = await frozen(() => settingsPut(candidate, copy.file, { journalModuleEnabled: value }));
      assert.equal(put.statusCode, 200);
      assert.equal(put.payload.journalModuleEnabled, value, 'the write still stores the preference');
      assert.equal(put.payload.journalUserSurface, false, 'and never un-hides the surface');
      const raw = new DatabaseSync(copy.file, { readOnly: true });
      const row = raw.prepare("SELECT value FROM app_settings WHERE key='journal_module_enabled'").get();
      raw.close();
      assert.equal(row.value, value ? '1' : '0');
    }
  });

  test('preference ' + variant + ': the worker gate still reads the stored preference', { skip: SKIP }, async () => {
    const fixture = await fixtureFor(prior, variant);
    const tick = async (tree) => {
      const copy = copyFixture(fixture);
      const db = new FileDb(copy.file);
      const calls = [];
      const http = {
        async requestJsonIpv4(request) {
          calls.push(request);
          return { statusCode: 404, body: {} };
        },
      };
      try {
        const enabled = await tree.replication.journalModuleEnabled(db);
        assert.equal(enabled, rawPreference(tree, variant));
        const result = frozen(() => tree.replication.runReplicationTick(db, http, fs, {
          gateway_device_eui: GATEWAY_EUI,
          server_url: 'https://cloud.invalid',
          sync_token: 'fixture-journal-token',
          release_id: EXPORT_BUILD.edgeBuildVersion,
          schema_fingerprint: 'a'.repeat(64),
          photo_cache_bytes: 1024 * 1024,
          min_free_bytes: 1024 * 1024,
          media_root: fs.realpathSync(copy.mediaRoot),
        }));
        if (enabled) {
          // A gateway with no linked workspace still probes capabilities.
          await assert.rejects(result, { code: 'workspace_not_linked' });
          assert.equal(calls.length, 1);
          assert.match(calls[0].url, /\/capabilities$/);
        } else {
          assert.equal((await result).capability_state, 'disabled');
          assert.deepEqual(calls, []);
        }
        assert.deepEqual(sameSnapshot(fixture.before, snapshot(copy.file, copy.mediaRoot)), []);
        return calls;
      } finally {
        db.close();
      }
    };
    assert.deepEqual(await tick(candidate), await tick(prior));
  });
}

test('every user HTTP route answers the same disabled response after the controls', { skip: SKIP }, async () => {
  const fixture = await fixtureFor(prior, '1');
  const copy = copyFixture(fixture);
  const refused = [undefined, 'Basic x', 'Bearer malformed', 'Bearer ' + token('wrong-secret', { userId: 1, username: 'field-user', exp: Date.now() + 60_000 }),
    'Bearer ' + token(SECRET, { userId: 1, username: 'field-user', exp: Date.now() - 60_000 })];
  const controls = newCounter();
  for (const route of ROUTES) {
    for (const authorization of refused) {
      const response = await journalRequest(candidate, copy.file, controls, route, authorization);
      assert.equal(response.statusCode, 401, route.join(' ') + ' must answer a refused bearer with 401');
    }
  }
  for (const route of ROUTES) {
    const response = await journalRequest(candidate, copy.file, controls, route, bearer(1, 'field-user'), '');
    assert.equal(response.statusCode, 503, route.join(' '));
    assert.equal(response.payload.error, 'auth_unavailable');
  }
  assert.deepEqual(controls, { opens: 0, statements: 0 }, '401 and 503 responses open no database');

  const answers = [];
  const hidden = newCounter();
  // A signed token for the owner, and for a user that does not exist: both get the same answer.
  for (const authorization of [bearer(1, 'field-user'), bearer(99, 'ghost')]) {
    for (const route of ROUTES) {
      const response = await journalRequest(candidate, copy.file, hidden, route, authorization);
      assert.deepEqual(
        { statusCode: response.statusCode, error: response.payload && response.payload.error },
        { statusCode: 404, error: 'journal_module_disabled' },
        route.join(' ') + ' must answer a valid signature with the uniform disabled response'
      );
      answers.push({ payload: response.payload, headers: response.headers });
    }
  }
  assert.deepEqual(hidden, { opens: 0, statements: 0 }, 'the disabled answer opens no database and runs no statement');
  for (const answer of answers.slice(1)) assert.deepEqual(answer, answers[0], 'one answer for every method, path and principal');
  assert.deepEqual(sameSnapshot(fixture.before, snapshot(copy.file, copy.mediaRoot)), [],
    'probing every route, writes included, changes no stored row');
});

test('a database backup plus the owned media restores the same state and exports the same bytes', { skip: SKIP }, async () => {
  const fixture = await fixtureFor(prior, '1');
  const backupDir = fs.mkdtempSync(path.join(TEMP_ROOT, 'bk-'));
  await backupTo(fixture.file, path.join(backupDir, 'farming.db'));
  fs.cpSync(fixture.mediaRoot, path.join(backupDir, 'media'), { recursive: true });
  // Restore into an empty directory.
  const restoreDir = fs.mkdtempSync(path.join(TEMP_ROOT, 'rs-'));
  fs.copyFileSync(path.join(backupDir, 'farming.db'), path.join(restoreDir, 'farming.db'));
  fs.cpSync(path.join(backupDir, 'media'), path.join(restoreDir, 'media'), { recursive: true });
  const restored = snapshot(path.join(restoreDir, 'farming.db'), path.join(restoreDir, 'media'));
  assert.deepEqual(sameSnapshot(fixture.before, restored), [], 'the restored database and media equal the checkpoint');
  // The database alone does not carry the media; the inventory proves the files came from the copy.
  assert.deepEqual(Object.keys(restored.media).sort(), Object.keys(fixture.before.media).sort());
  // Attachment references resolve to the restored bytes by relative path.
  const raw = new DatabaseSync(path.join(restoreDir, 'farming.db'), { readOnly: true });
  const refs = raw.prepare('SELECT local_path, sha256, size_bytes FROM journal_media_files').all();
  const attachments = raw.prepare('SELECT local_relpath, sha256, size_bytes FROM journal_attachments').all();
  raw.close();
  assert.ok(attachments.length > 0, 'the checkpoint carries an attachment reference');
  for (const ref of attachments) {
    const bytes = fs.readFileSync(path.join(restoreDir, 'media', ref.local_relpath));
    assert.equal(sha256(bytes), ref.sha256);
    assert.equal(bytes.length, ref.size_bytes);
  }
  for (const ref of refs) {
    const relative = path.relative(fixture.mediaRoot, ref.local_path);
    const bytes = fs.readFileSync(path.join(restoreDir, 'media', relative));
    assert.equal(sha256(bytes), ref.sha256);
    assert.equal(bytes.length, ref.size_bytes);
  }
  const candidateExport = await frozen(() => exportBytes(candidate, path.join(restoreDir, 'farming.db')), 3000);
  const priorExport = await frozen(() => exportBytes(prior, fixture.file), 3000);
  assert.deepEqual(candidateExport, priorExport, 'the retained internal exporters give the prior bytes from the restored copy');
});

test('valid inbound commands and their acknowledgements match the prior tree on matched copies', { skip: SKIP }, async () => {
  const fixture = await fixtureFor(prior, '1');
  const results = {};
  for (const [label, tree] of [['prior', prior], ['candidate', candidate]]) {
    const copy = copyFixture(fixture);
    const db = new FileDb(copy.file);
    try {
      const acks = [];
      await frozen(async () => {
        for (const envelope of inboundEnvelopes(tree.journal)) {
          const outcome = await tree.journal.applyJournalCommand(db, envelope, { gateway_device_eui: GATEWAY_EUI });
          assert.equal(outcome.handled, true);
          assert.equal(outcome.ack.result, 'APPLIED', envelope.commandType + ': ' + JSON.stringify(outcome.ack));
          acks.push(outcome.ack);
          const afterApply = snapshot(copy.file, copy.mediaRoot);
          const replay = await tree.journal.applyJournalCommand(db, envelope, { gateway_device_eui: GATEWAY_EUI });
          assert.equal(replay.handled, true, 'an exact replay is still answered');
          assert.deepEqual(replay.ack, outcome.ack, 'and returns the stored acknowledgement');
          // A replay may requeue its acknowledgement. It must not change domain rows or the command ledger.
          const afterReplay = snapshot(copy.file, copy.mediaRoot);
          delete afterApply.tables.command_ack_outbox;
          delete afterReplay.tables.command_ack_outbox;
          assert.deepEqual(sameSnapshot(afterApply, afterReplay), []);
        }
      }, 2000);
      results[label] = {
        acks,
        snapshot: snapshot(copy.file, copy.mediaRoot),
        exports: await frozen(() => exportBytes(tree, copy.file), 3000),
      };
    } finally {
      db.close();
    }
  }
  assert.deepEqual(results.candidate.acks, results.prior.acks, 'acknowledgements equal the prior tree');
  assert.deepEqual(results.candidate.exports, results.prior.exports, 'exports agree after the same inputs');
  assert.deepEqual(sameSnapshot(results.prior.snapshot, results.candidate.snapshot), [], 'matched states equal after the same inputs');
  const grown = Object.keys(results.candidate.snapshot.tables)
    .filter((name) => results.candidate.snapshot.tables[name].rows.size > fixture.before.tables[name].rows.size);
  assert.deepEqual(diff(fixture.before, results.candidate.snapshot, grown), [],
    'inbound commands add rows only; no pre-existing named row changes');
  for (const table of ['journal_entries', 'journal_plots', 'journal_vocab', 'journal_plot_groups']) {
    assert.ok(grown.includes(table), table + ' records the applied inbound commands');
  }
});

test('rollback: the prior tree reads the candidate-touched file exactly as before', { skip: SKIP }, async () => {
  const fixture = await fixtureFor(prior, '1');
  const copy = copyFixture(fixture);
  await frozen(() => settingsGet(candidate, copy.file));
  const settings = await frozen(() => settingsGet(prior, copy.file));
  assert.equal(settings.statusCode, 200);
  assert.deepEqual(sameSnapshot(fixture.before, snapshot(copy.file, copy.mediaRoot)), []);
  assert.deepEqual(await frozen(() => exportBytes(prior, copy.file), 3000), await frozen(() => exportBytes(prior, fixture.file), 3000));
});
