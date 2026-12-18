'use strict';

const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');

const generator = require('./generate-sync-trigger-source.js');
const { verifySingleDefinitionTriggers } = require('./verify-trigger-body-parity.js');

const SEED = path.join(path.dirname(__dirname), 'database/seed-blank.sql');
const MIGRATIONS = path.join(path.dirname(__dirname), 'database/migrations/ordered');
// The delayed dendro-compute-fn rewrite that 0086 retired, byte for byte as it
// shipped before 0086. Fixtures reintroduce it to prove both guards reject it.
const ANCHOR = '  `ALTER TABLE device_data ADD COLUMN swt_3 REAL`,\n';
const OLD_DELAYED_DROP = '  `DROP TRIGGER IF EXISTS sync_dendro_to_readings`,\n';
const OLD_DELAYED_CREATE = '  `CREATE TRIGGER IF NOT EXISTS sync_dendro_to_readings AFTER INSERT ON device_data WHEN NEW.dendro_position_mm IS NOT NULL BEGIN INSERT OR IGNORE INTO dendrometer_readings(deveui,position_um,adc_v,adc_ch0v,adc_ch1v,dendro_ratio,dendro_mode_used,bat_v,is_valid,recorded_at) VALUES(NEW.deveui,ROUND(NEW.dendro_position_mm*1000),NEW.adc_ch0v,NEW.adc_ch0v,NEW.adc_ch1v,NEW.dendro_ratio,NEW.dendro_mode_used,NEW.bat_v,COALESCE(NEW.dendro_valid,1),NEW.recorded_at); END`,\n';

function writeFlow(flowPath, mutate) {
  const flow = JSON.parse(fs.readFileSync(generator.FLOW_PATHS[0], 'utf8'));
  mutate(flow);
  fs.writeFileSync(flowPath, `${JSON.stringify(flow, null, 2)}\n`);
}

function fixture(t) {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'sync-trigger-source-'));
  t.after(() => fs.rmSync(dir, { recursive: true, force: true }));
  const flowPath = path.join(dir, 'flows.json');
  const seedPath = path.join(dir, 'seed.sql');
  const canonicalPath = path.join(dir, 'canonical.json');
  fs.copyFileSync(SEED, seedPath);
  fs.copyFileSync(generator.FLOW_PATHS[0], flowPath);
  generator.writeCanonical(generator.referenceSnapshot({ seedPath, flowPaths: [flowPath, flowPath] }), canonicalPath);
  return { flowPath, seedPath, canonicalPath };
}

function reintroduceDelayed(flowPath, lines) {
  writeFlow(flowPath, (flow) => {
    const dendro = flow.find((entry) => entry.id === 'dendro-compute-fn');
    const before = dendro.func;
    assert.equal(before.split(ANCHOR).length, 2);
    dendro.func = before.replace(ANCHOR, ANCHOR + lines.join(''));
    assert.notEqual(dendro.func, before);
  });
}

test('canonical source covers the sync-init-fn runtime owner only and is deterministic', () => {
  const first = generator.referenceSnapshot({ flowPaths: [generator.FLOW_PATHS[0], generator.FLOW_PATHS[0]] });
  const second = generator.referenceSnapshot({ flowPaths: [generator.FLOW_PATHS[0], generator.FLOW_PATHS[0]] });
  assert.equal(first.triggers.length, 30);
  assert.deepEqual(first, second);
  assert.deepEqual(first, generator.loadCanonical());
  assert.equal(new Set(first.triggers.map((entry) => entry.name)).size, 30);
  assert.ok(first.triggers.some((entry) => entry.name === 'trg_sync_zones_defaults_ai'));
  assert.deepEqual(first.owners.map((owner) => owner.nodeId), ['sync-init-fn']);
  assert.equal(first.owners[0].statements.length, 60);
  assert.ok(first.owners[0].statements.some((entry) => entry.kind === 'drop'));
  assert.ok(first.owners[0].statements.some((entry) => entry.kind === 'create'));
  for (const name of generator.MIGRATION_OWNED_RUNTIME_TRIGGERS) {
    assert.ok(!first.triggers.some((entry) => entry.name === name), `${name} has a runtime definition`);
    assert.ok(!first.owners[0].statements.some((entry) => entry.name === name), `${name} has a runtime owner reference`);
  }
});

test('one canonical definition renders both maintained profile regions', () => {
  const source = generator.loadCanonical();
  const current = fs.readFileSync(generator.FLOW_PATHS[0], 'utf8');
  assert.equal(generator.renderProfiles(source, [generator.FLOW_PATHS[0]]), current);
  const changed = JSON.parse(JSON.stringify(source));
  const entry = changed.triggers.find((candidate) => candidate.name === 'trg_sync_users_uuid_ai');
  const before = entry.sql;
  entry.sql = entry.sql.replace('WHERE id = NEW.id;', 'WHERE id = NEW.id AND 1 = 1;');
  assert.notEqual(entry.sql, before);
  assert.notEqual(generator.renderProfiles(changed, [generator.FLOW_PATHS[0]]), current);
});

test('check rejects a real trigger-body mutation and a missing sync-init DROP', (t) => {
  const { flowPath, seedPath, canonicalPath } = fixture(t);
  generator.checkCanonical(canonicalPath, { seedPath, flowPaths: [flowPath, flowPath] });

  writeFlow(flowPath, (flow) => {
    const sync = flow.find((entry) => entry.id === 'sync-init-fn');
    const before = sync.func;
    sync.func = before.replace(
      'UPDATE users SET user_uuid = lower(hex(randomblob(16))) WHERE id = NEW.id;',
      'UPDATE users SET user_uuid = lower(hex(randomblob(16))) WHERE id = NEW.id; SELECT 1;'
    );
    assert.notEqual(sync.func, before);
  });
  assert.throws(
    () => generator.checkCanonical(canonicalPath, { seedPath, flowPaths: [flowPath, flowPath] }),
    /generated trigger regions are stale/
  );

  fs.copyFileSync(generator.FLOW_PATHS[0], flowPath);
  writeFlow(flowPath, (flow) => {
    const sync = flow.find((entry) => entry.id === 'sync-init-fn');
    const before = sync.func;
    sync.func = before.replace('  "DROP TRIGGER IF EXISTS trg_sync_users_uuid_ai",\n', '');
    assert.notEqual(sync.func, before);
  });
  assert.throws(
    () => generator.checkCanonical(canonicalPath, { seedPath, flowPaths: [flowPath, flowPath] }),
    /ordered DROP\/CREATE statements differ/
  );
});

for (const [name, lines, verbs] of [
  ['a reintroduced old delayed DROP + CREATE', [OLD_DELAYED_DROP, OLD_DELAYED_CREATE], ['DROP', 'CREATE']],
  ['a reintroduced old delayed CREATE', [OLD_DELAYED_CREATE], ['CREATE']],
  ['a DROP-only regression', [OLD_DELAYED_DROP], ['DROP']],
]) {
  test(`both guards reject ${name} of the 0086-owned trigger in dendro-compute-fn`, (t) => {
    const { flowPath, seedPath, canonicalPath } = fixture(t);
    assert.deepEqual(generator.migrationOwnedRuntimeDdl(flowPath), []);
    assert.deepEqual(verifySingleDefinitionTriggers({ flowsPaths: [flowPath], seedPath, migrationsDir: MIGRATIONS }), []);

    reintroduceDelayed(flowPath, lines);

    // Generator --check entry point.
    const found = generator.migrationOwnedRuntimeDdl(flowPath);
    assert.deepEqual(found.map((line) => line.match(/: (DROP|CREATE) of/)[1]), verbs);
    assert.throws(
      () => generator.checkCanonical(canonicalPath, { seedPath, flowPaths: [flowPath, flowPath] }),
      /dendro-compute-fn\.func: (DROP|CREATE) of migration-owned trigger sync_dendro_to_readings/
    );
    // --write refuses instead of rendering over (and keeping) the stale rewrite.
    assert.throws(() => generator.assertNoMigrationOwnedRuntimeDdl([flowPath]), /migration-owned trigger sync_dendro_to_readings/);

    // verify-trigger-body-parity's single-definition guard.
    const parity = verifySingleDefinitionTriggers({ flowsPaths: [flowPath], seedPath, migrationsDir: MIGRATIONS });
    assert.equal(parity.length, verbs.length);
    for (const verb of verbs) {
      assert.ok(parity.some((line) => line.includes(`dendro-compute-fn.func has 1 ${verb} statement(s)`)), parity.join('\n'));
    }
  });
}

test('the single-definition guard requires exactly one seed CREATE and one 0086 CREATE', (t) => {
  const { flowPath, seedPath } = fixture(t);
  const seed = fs.readFileSync(seedPath, 'utf8');
  const start = seed.indexOf('CREATE TRIGGER sync_dendro_to_readings');
  const end = seed.indexOf('\nEND;', start) + '\nEND;'.length;
  assert.ok(start > 0 && end > start);
  fs.writeFileSync(seedPath, seed.slice(0, start) + seed.slice(end));
  assert.match(
    verifySingleDefinitionTriggers({ flowsPaths: [flowPath], seedPath, migrationsDir: MIGRATIONS }).join('\n'),
    /seed-blank\.sql must CREATE it exactly once \(found 0\)/
  );
  fs.writeFileSync(seedPath, seed.slice(0, end) + '\n' + seed.slice(start, end) + seed.slice(end));
  assert.match(
    verifySingleDefinitionTriggers({ flowsPaths: [flowPath], seedPath, migrationsDir: MIGRATIONS }).join('\n'),
    /found 2/
  );
  assert.match(
    verifySingleDefinitionTriggers({ flowsPaths: [flowPath], seedPath: SEED, migrationsDir: path.dirname(seedPath) }).join('\n'),
    /0086__dendrometer_projection_evidence\.sql must CREATE it exactly once \(found 0\)/
  );
});

test('a canonical source that gives the 0086-owned trigger a runtime definition is refused', (t) => {
  const { canonicalPath } = fixture(t);
  const source = JSON.parse(fs.readFileSync(canonicalPath, 'utf8'));
  source.triggers.unshift({ name: 'sync_dendro_to_readings', sql: OLD_DELAYED_CREATE.trim().slice(1, -2) });
  fs.writeFileSync(canonicalPath, generator.stableJson(source));
  assert.throws(() => generator.loadCanonical(canonicalPath), /migration-owned triggers must not have a runtime definition/);
});
