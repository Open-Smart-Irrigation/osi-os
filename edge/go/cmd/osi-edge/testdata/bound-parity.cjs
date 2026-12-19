'use strict';

// Use the pinned safety harness's local helpers without registering its own tests.
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const { createRequire } = require('node:module');
const { compileFunction } = require('node:vm');
const harness = path.resolve(process.argv[2], 'scripts/test-valve-command-safety-path.js');
const source = fs.readFileSync(harness, 'utf8');
const boundary = source.indexOf("\ntest('");
assert.ok(source.includes('function ackRows(') && boundary > source.indexOf('function ackRows('));
const load = compileFunction(source.slice(source.indexOf('\n'), boundary) +
  '\nreturn { seedDb, fakeChirpstack, pendingCommand, deliver, stregaDownlinks, ACK_OUT, VALVE, GATEWAY };',
  ['require', '__dirname'], { filename: harness });
const { seedDb, fakeChirpstack, pendingCommand, deliver, stregaDownlinks, ACK_OUT, VALVE, GATEWAY } =
  load(createRequire(harness), path.dirname(harness));
const actor = 'aaaaaaaa-1111-4111-8111-111111111111';
const tables = ['applied_commands', 'valve_actuation_expectations', 'command_ack_outbox'];

function snapshot(db) {
  // DatabaseSync returns null-prototype rows. Normalize them before
  // comparing against independent structured clones and JSON copies.
  return Object.fromEntries(tables.map(name => [name,
    db.prepare('SELECT * FROM ' + name + ' ORDER BY rowid').all().map(row => ({ ...row }))]));
}

function copyInto(db, records) {
  for (const name of tables) {
    for (const row of records[name]) {
      const columns = Object.keys(row);
      db.prepare('INSERT INTO ' + name + '(' + columns.join(',') + ') VALUES (' +
        columns.map(() => '?').join(',') + ')').run(...Object.values(row));
    }
  }
}

// Capture synchronously inside the fake, after dispatch.js commits ATTEMPTED
// and before the transport can settle. Count attempts, including failed calls.
async function write(kind, outcome, conflict = false, unscoped = false) {
  const db = seedDb();
  try {
    const command = pendingCommand(9, kind, {});
    const now = Date.now();
    const expiresAt = new Date(now + 300000).toISOString();
    const effectKey = 'irrigation:manual:' + VALVE + ':cloud:' + command.eventUuid;
    Object.assign(command, { actorUserUuid: actor, effectKey, leasedToGateway: GATEWAY,
      createdAt: new Date(now).toISOString(), expiresAt,
      payload: { device_eui: VALVE, action: 'OPEN_FOR_DURATION', duration_seconds: 300,
        expires_at: expiresAt, actor_user_uuid: actor, effect_key: effectKey } });
    // On an unscoped gateway the envelope actor does not populate the payload.
    if (unscoped) delete command.payload.actor_user_uuid;
    if (conflict) command.payload.command_id = 999; // test-conditional-irrigation-writer-wrappers.js:239-274
    const { lib } = fakeChirpstack([]);
    const client = lib.createProvisioningClientFromEnv();
    const accept = client.enqueueDownlink.bind(client);
    let reserved, attempts = 0;
    client.enqueueDownlink = async item => {
      attempts++;
      reserved = snapshot(db);
      if (outcome === 'UNKNOWN') throw new Error('transport timeout');
      if (outcome === 'REJECTED_PERMANENT') {
        throw Object.assign(new Error('rejected'), { provenance: 'chirpstack_enqueue_preacceptance',
          grpcCode: 3, step: 'enqueueDownlink' });
      }
      return accept(item);
    };
    const run = await deliver(db, [structuredClone(command)], { chirpstack: lib });
    assert.equal(attempts, 1, 'initial enqueue count ' + attempts + ': ' + JSON.stringify(run.warnings));
    assert.equal(stregaDownlinks(run.outputs).length, outcome === 'APPLIED' ? 1 : 0);
    const settled = snapshot(db);
    if (unscoped) {
      assert.deepEqual(reserved.applied_commands, []);
      assert.deepEqual(reserved.command_ack_outbox, []);
      assert.equal(reserved.valve_actuation_expectations.length, 1);
      const owner = reserved.valve_actuation_expectations[0];
      assert.deepEqual([owner.command_id, owner.device_eui, JSON.parse(owner.transport_json).phase],
        ['9', VALVE, 'ATTEMPTED']);
      assert.equal(settled.applied_commands.length, 1);
      const row = settled.applied_commands[0];
      assert.deepEqual([row.command_id, row.device_eui, row.command_type, row.result, row.effect_key],
        ['9', VALVE, kind, 'APPLIED', null]);
      assert.equal(settled.command_ack_outbox.length, 1);
      assert.equal(settled.command_ack_outbox[0].payload_json, row.result_detail);
      return { command, reserved, settled };
    }
    for (const [state, result] of [[reserved, 'IN_PROGRESS'], [settled, outcome]]) {
      assert.equal(state.applied_commands.length, 1);
      const row = state.applied_commands[0];
      assert.deepEqual([row.command_id, row.command_type, row.effect_key, row.device_eui, row.originator, row.result],
        ['9', kind, effectKey, VALVE, actor, result]);
      assert.equal(state.valve_actuation_expectations.length, 1);
      const owner = state.valve_actuation_expectations[0];
      assert.equal(owner.command_id, '9');
      assert.equal(owner.effect_key, effectKey);
      assert.equal(JSON.parse(owner.transport_json).phase, result === 'IN_PROGRESS' ? 'ATTEMPTED' :
        result === 'APPLIED' ? 'ACCEPTED' : result === 'UNKNOWN' ? 'UNKNOWN' : 'enqueue_rejected');
    }
    assert.equal(reserved.command_ack_outbox.length, 0);
    assert.equal(settled.command_ack_outbox.length, 1);
    if (outcome === 'UNKNOWN') {
      const ack = JSON.parse(settled.command_ack_outbox[0].payload_json);
      assert.equal(ack.result, 'FAILED_RETRYABLE');
      assert.equal(ack.effectKey, undefined);
      assert.equal(settled.command_ack_outbox[0].delivered_at, null);
    }
    return { command, reserved, settled };
  } finally { db.close(); }
}

async function replay(name, command, before) {
  const db = seedDb();
  try {
    copyInto(db, before);
    const { lib } = fakeChirpstack([]);
    let attempts = 0;
    lib.createProvisioningClientFromEnv().enqueueDownlink = async () => {
      attempts++;
      throw new Error('duplicate enqueue');
    };
    const run = await deliver(db, [structuredClone(command)], { chirpstack: lib });
    assert.equal(attempts, 0, name + ' duplicate enqueue');
    assert.deepEqual(stregaDownlinks(run.outputs), []);
    const answers = run.outputs.filter(o => o.nodeId === ACK_OUT).map(o => JSON.parse(o.msg.payload));
    const after = snapshot(db);
    assert.deepEqual(after.valve_actuation_expectations, before.valve_actuation_expectations);
    assert.equal(after.applied_commands.length, 1);
    assert.deepEqual(after.command_ack_outbox.filter(row => row.delivered_at != null),
      before.command_ack_outbox.filter(row => row.delivered_at != null));
    const pending = after.command_ack_outbox.filter(row => row.delivered_at == null);
    if (name === 'mismatch' || name === 'keyless' || name === 'foreign') {
      assert.ok(run.warnings.some(w => w.includes('Command dedupe failed closed') &&
        /Cannot bind pending valve|no stored effect key|Pending valve answer belongs/.test(w)), run.warnings.join());
      assert.deepEqual(answers, []);
      assert.deepEqual(after, before);
    } else {
      assert.equal(answers.length, 1, name + JSON.stringify(run.warnings));
      assert.equal(pending.length, 1);
      assert.deepEqual(JSON.parse(pending[0].payload_json), answers[0]);
    }
    return { name, command, before, answer: answers[0] || null, ledger: after.applied_commands[0],
      wire: pending.length ? pending[0].payload_json : null, ledgerRows: after.applied_commands.length };
  } finally { db.close(); }
}

async function corpus() {
  const open = await write('OPEN_FOR_DURATION', 'UNKNOWN');
  const generic = await write('VALVE_COMMAND', 'APPLIED');
  const rejected = await write('OPEN_FOR_DURATION', 'REJECTED_PERMANENT');
  const conflict = await write('VALVE_COMMAND', 'APPLIED', true);
  const cases = [];
  const add = async (...args) => cases.push(await replay(...args));
  const other = structuredClone(open.command);
  other.eventUuid = 'abcdef02-2345-6789-abcd-0123456789ab';
  other.effectKey = other.payload.effect_key = 'irrigation:manual:' + VALVE + ':cloud:' + other.eventUuid;
  await add('mismatch', other, open.reserved);
  await add('open', open.command, open.reserved);
  await add('generic', generic.command, generic.reserved);
  await add('conflict', conflict.command, conflict.reserved);
  // Explicit fault controls on copies of genuine reservations.
  const missing = structuredClone(open.reserved);
  missing.valve_actuation_expectations = [];
  await add('missing', open.command, missing);
  const keyless = structuredClone(generic.reserved);
  keyless.applied_commands[0].effect_key = null;
  await add('keyless', generic.command, keyless);
  const foreign = structuredClone(open.reserved);
  foreign.command_ack_outbox = open.settled.command_ack_outbox;
  await add('foreign', open.command, foreign);
  await add('pending', open.command, open.settled);
  for (const [name, sample] of [['timeout', open], ['accepted', generic], ['rejected', rejected]]) {
    const delivered = structuredClone(sample.settled);
    delivered.command_ack_outbox[0].delivered_at = new Date().toISOString();
    await add(name, sample.command, delivered);
  }
  // A second delivery ID for the accepted issuance: replayAck(row, 10, false)
  // through the effect-key lookup (osi-command-ledger/index.js:795-802).
  const cross = structuredClone(generic.command);
  cross.commandId = 10;
  const crossed = structuredClone(generic.settled);
  crossed.command_ack_outbox[0].delivered_at = new Date().toISOString();
  await add('cross', cross, crossed);
  // A crash between the rejection's expectation write and its ledger settle
  // (live-transport.js:330-343): the IN_PROGRESS owner, the settled
  // expectation and no answer. 0.9 recovers it through provenRejection.
  const crash = { applied_commands: structuredClone(rejected.reserved.applied_commands),
    valve_actuation_expectations: structuredClone(rejected.settled.valve_actuation_expectations),
    command_ack_outbox: [] };
  await add('crash-rejected', rejected.command, crash);
  const unproven = structuredClone(crash);
  const record = JSON.parse(unproven.valve_actuation_expectations[0].transport_json);
  delete record.failed_at;
  unproven.valve_actuation_expectations[0].transport_json = JSON.stringify(record);
  await add('crash-rejected-unproven', rejected.command, unproven);
  const twice = structuredClone(crash);
  const copy = structuredClone(crash.valve_actuation_expectations[0]);
  copy.expectation_id += '-2';
  twice.valve_actuation_expectations.push(copy);
  await add('crash-rejected-twice', rejected.command, twice);
  // The Go writer's record in the same state (sync_cloud_valve_test.go
  // TestSyncPendingDispatchRejectedCrashWindow), fed unchanged, then four
  // one-field mutants that 0.9's reader must refuse.
  const go = JSON.parse(fs.readFileSync(path.join(__dirname, 'crash-rejected-go.json'), 'utf8'));
  await add('crash-rejected-go', go.command, structuredClone(go.before));
  for (const [name, edit] of [
    ['crash-rejected-go-no-ms', t => { t.failed_at = t.failed_at.replace(/\.\d{3}Z$/, 'Z'); }],
    ['crash-rejected-go-snapshot-case', t => { t.effect_snapshot.device_eui = t.effect_snapshot.device_eui.toLowerCase(); }],
    ['crash-rejected-go-no-code', t => { delete t.failure_code; }],
    ['crash-rejected-go-queue', t => { t.queue_id = 'q'; }],
  ]) {
    const before = structuredClone(go.before);
    const row = before.valve_actuation_expectations[0];
    const transport = JSON.parse(row.transport_json);
    const original = JSON.stringify(transport);
    edit(transport);
    assert.notEqual(JSON.stringify(transport), original, name);
    row.transport_json = JSON.stringify(transport);
    await add(name, go.command, before);
  }
  const plain = await write('OPEN_FOR_DURATION', 'APPLIED', false, true);
  cases.push({ name: 'unscoped-attempt', command: plain.command, before: plain.reserved },
    { name: 'unscoped-success', command: plain.command, before: plain.settled });
  process.stdout.write(JSON.stringify(cases));
}
corpus().catch(error => { console.error(error); process.exitCode = 1; });
