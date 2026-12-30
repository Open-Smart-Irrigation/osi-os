#!/usr/bin/env node
'use strict';

const assert = require('node:assert/strict');
const { functionSource } = require('./flow-function-source');
const test = require('node:test');
const {
  executeFunction,
  facadeDb,
  loadNode,
  makeAuthHeader,
  seedScopedDb,
} = require('./lib/scoped-access-harness');
const scopeHelper = require(
  '../conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-scope-helper'
);
const valveControl = require(
  '../conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-valve-control'
);
const commandLedger = require(
  '../conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-command-ledger'
);
const valvePush = valveControl.push;
const valveStore = valveControl.store;

const AUTH_SECRET = 'scoped-access-test-secret';
const ENV = {
  AUTH_TOKEN_SECRET: AUTH_SECRET,
  OSI_SCOPED_ACCESS: '1',
};

// The fixture uses a real ChirpStack EUI so authorization, persistence,
// encoding, and transport all receive the same identity. No post-authorization
// rewrite is permitted: that would allow the scope decision and physical
// effect to target different devices.
const VALVE_EUI = '0016C001F1000001';
const TRANSPORT_ENV = {
  ...ENV,
  CHIRPSTACK_APP_ACTUATORS: 'scoped-access-test',
  DEVICE_EUI: '0016C001F1000002',
};

function controlledRuntime() {
  const base = Date.parse('2026-10-18T10:00:00.000Z');
  const bootId = 'scoped-access-test-boot';
  const fs = {
    readFileSync(file) {
      if (file === '/proc/sys/kernel/random/boot_id') return `${bootId}\n`;
      if (file === '/proc/uptime') return '0 0\n';
      if (file === '/var/run/osi-irrigation-clock.json') {
        return JSON.stringify({ boot_id: bootId, epoch_ms: base, uptime_ms: 0, stratum: 1 });
      }
      throw Object.assign(new Error('fixture path unavailable'), { code: 'ENOENT' });
    },
  };
  return {
    clockOptions: {
      fs,
      bootPath: '/proc/sys/kernel/random/boot_id',
      uptimePath: '/proc/uptime',
      markerPath: '/var/run/osi-irrigation-clock.json',
      rejectionPath: '/tmp/scoped-access-test-clock-rejection.json',
      fallbackPath: '/tmp/scoped-access-test-clock-rejection-fallback.json',
    },
    runtimeNow: () => base,
  };
}

function encoderLibraries(db) {
  return {
    require(name) {
      if (name === 'osi-db-helper') {
        return { ok: true, value: { Database: function Database() { return facadeDb(db); } } };
      }
      if (name === 'osi-command-ledger') return { ok: true, value: commandLedger };
      if (name === 'osi-valve-control') {
        return {
          ok: true,
          value: {
            ...valveControl,
            executeValveAttempt(args) {
              return valveControl.executeValveAttempt({ ...args, trustedContext: controlledRuntime() });
            },
          },
        };
      }
      return { ok: false, error: `unregistered in scoped-access encoder: ${name}` };
    },
  };
}

async function executeValveChain(db, msg, env = ENV) {
  const authorized = await executeFunction(loadNode('write-strega-expectation'), { msg, env, db });
  if (!authorized.result) return { authorized, transport: null, downlinkCalls: [] };
  const downlinkCalls = [];
  const transport = await executeFunction(loadNode('cdbaa3891d40d7a1'), {
    msg: authorized.result,
    env: { ...TRANSPORT_ENV, ...env, CHIRPSTACK_APP_ACTUATORS: 'scoped-access-test' },
    db,
    osiLibModules: {},
    libOverrides: {
      osiLib: encoderLibraries(db),
      chirpstack: {
        createProvisioningClientFromEnv() {
          return {
            async enqueueDownlink(item) {
              downlinkCalls.push(item);
              return { id: `scoped-access-queue-${downlinkCalls.length}` };
            },
          };
        },
      },
    },
  });
  return { authorized, transport, downlinkCalls };
}

function assertDownlinkCount(response, expected, message) {
  assert.equal(response.downlinkCalls.length, expected, message);
}

function valveRequest(userId, username, deveui = VALVE_EUI) {
  return {
    // Node-RED's http in node always sets _msgid; the valve route refuses a
    // request without one (osi-os #377).
    _msgid: 'scoped-valve-request',
    req: {
      headers: {
        authorization: makeAuthHeader({
          userId,
          username,
          secret: AUTH_SECRET,
        }),
      },
      params: { deveui },
      query: {},
    },
    payload: {
      action: 'OPEN_FOR_DURATION',
      duration_minutes: 10,
    },
  };
}

function scopedRequest(userId, username, method, path, params = {}, body = {}) {
  return {
    req: {
      method,
      path,
      headers: {
        authorization: makeAuthHeader({
          userId,
          username,
          secret: AUTH_SECRET,
        }),
      },
      params,
      query: {},
      body,
    },
    payload: body,
  };
}

async function executeValveBoundary(db, userId, username, deveui) {
  scopeHelper._resetForTests();
  return executeFunction(loadNode('83bb4a452dd9ae37'), {
    msg: valveRequest(userId, username, deveui),
    env: ENV,
    db,
  });
}

test('W1: valve boundary allows in-scope researchers and records the actor', async () => {
  const db = seedScopedDb(VALVE_EUI);
  try {
    const response = await executeValveBoundary(db, 2, 'res1', VALVE_EUI);
    assert.ok(response.result[0]);
    assert.equal(response.result[0].actor_user_uuid, 'u-res1');
  } finally {
    db.close();
  }
});

test('W1: valve boundary hides foreign devices and rejects viewers or disabled users', async () => {
  const db = seedScopedDb(VALVE_EUI);
  try {
    const foreign = await executeValveBoundary(db, 1, 'admin1', VALVE_EUI);
    assert.equal(foreign.result[1].statusCode, 404);

    const viewer = await executeValveBoundary(db, 3, 'view1', VALVE_EUI);
    assert.equal(viewer.result[1].statusCode, 403);

    db.prepare("UPDATE users SET disabled_at = '2026-07-01' WHERE id = 2").run();
    const disabled = await executeValveBoundary(db, 2, 'res1', VALVE_EUI);
    assert.equal(disabled.result[1].statusCode, 403);
  } finally {
    db.close();
  }
});

function expectationMessage(actorUuid = 'u-res1', commandId = 'manual-scope-test') {
  return {
    actor_user_uuid: actorUuid,
    _actorUserUuid: actorUuid,
    _stregaExpectationCommand: {
      command_type: 'OPEN_FOR_DURATION',
      action: 'OPEN_FOR_DURATION',
      duration_minutes: 10,
      device_eui: VALVE_EUI,
      zone_id: 1,
      command_id: commandId,
    },
    payload: {
      type: 'actuator_command',
      device: { devEui: VALVE_EUI, zone_id: 1 },
      data: {
        action: 'OPEN_FOR_DURATION',
        duration_minutes: 10,
      },
    },
  };
}

test('W1: enqueue rechecks fresh scope and records applied-command originator', async () => {
  scopeHelper._resetForTests();
  const db = seedScopedDb(VALVE_EUI);
  try {
    const response = await executeValveChain(db, expectationMessage());
    assert.ok(response.transport && response.transport.result[1], 'authorized command reaches the encoder and downlink boundary');
    assertDownlinkCount(response, 1, 'an authorized command must enqueue exactly one physical downlink');
    assert.equal(
      db.prepare(
        "SELECT originator FROM applied_commands WHERE command_id='manual-scope-test'"
      ).get().originator,
      'u-res1'
    );
  } finally {
    db.close();
  }
});

test('W1: revocation immediately stops enqueue before physical effect', async () => {
  scopeHelper._resetForTests();
  const db = seedScopedDb(VALVE_EUI);
  db.exec(`
    UPDATE irrigation_zones SET user_id = 1 WHERE id = 1;
    UPDATE user_zone_assignments
       SET deleted_at = '2026-07-01'
     WHERE user_uuid = 'u-res1' AND zone_uuid = 'z-1';
  `);
  try {
    const response = await executeValveChain(db, expectationMessage());
    assert.equal(response.transport.result[1], null, 'a revoked grant must never reach the downlink builder');
    assertDownlinkCount(response, 0, 'a revoked grant must produce zero physical downlinks');
    assert.equal(
      db.prepare(
        "SELECT COUNT(*) AS n FROM valve_actuation_expectations WHERE command_id='manual-scope-test'"
      ).get().n,
      0,
      'no actuation expectation row may be written for a revoked grant'
    );
    // R4: a revoked grant is now a terminal REJECTED_PERMANENT ack (reason scope_denied),
    // not a silently-dropped command left non-terminal for the cloud to keep redelivering.
    const applied = db.prepare(
      "SELECT result, result_detail FROM applied_commands WHERE command_id='manual-scope-test'"
    ).get();
    assert.ok(applied, 'a revoked grant must still produce a terminal rejection the cloud can observe');
    assert.equal(applied.result, 'REJECTED_PERMANENT');
    assert.equal(JSON.parse(applied.result_detail).reason, 'scope_denied');
  } finally {
    db.close();
  }
});

test('R4: a role-denied actor (real zone access, non-mutating role) also gets a terminal ack', async () => {
  scopeHelper._resetForTests();
  const db = seedScopedDb(VALVE_EUI);
  try {
    // u-view1 (role 'viewer') is genuinely granted to z-1 (g-2), the fixture valve's zone --
    // assertFreshDeviceAccess succeeds; canMutate is what denies this, a different throw
    // site than the revoked-grant case above, and both must queue the same kind of ack.
    const response = await executeValveChain(db, expectationMessage('u-view1'));
    assert.equal(response.transport.result[1], null, 'a role-denied actor must never reach the downlink builder');
    assertDownlinkCount(response, 0, 'a role-denied actor must produce zero physical downlinks');
    const applied = db.prepare(
      "SELECT result, result_detail FROM applied_commands WHERE command_id='manual-scope-test'"
    ).get();
    assert.ok(applied, 'a role-denied actor must still produce a terminal rejection, not a silent drop');
    assert.equal(applied.result, 'REJECTED_PERMANENT');
    assert.equal(JSON.parse(applied.result_detail).reason, 'scope_denied');
  } finally {
    db.close();
  }
});

test('X1: a transient scope-helper infra error is not treated as a scope decision', async () => {
  scopeHelper._resetForTests();
  const db = seedScopedDb(VALVE_EUI);
  try {
    // assertFreshDeviceAccess/canMutate throw httpError(status, ...) for a real deny
    // (.statusCode set). A plain Error with no .statusCode -- e.g. SQLITE_BUSY on the
    // scope SELECTs -- must be rethrown to the generic outer catch, not queued as an
    // irreversible REJECTED_PERMANENT for a legitimate command.
    const fakeScope = {
      async assertFreshDeviceAccess() {
        throw new Error('SQLITE_BUSY: database is locked');
      },
      canMutate() {
        return true;
      },
    };
    const failed = await executeFunction(loadNode('write-strega-expectation'), {
      msg: expectationMessage(),
      env: ENV,
      db,
      osiLibModules: { scope: fakeScope },
    });
    assert.equal(failed.result._stregaDispatchError.code, 'write_failed', 'must not actuate while the scope decision is unresolved');
    assert.equal(
      db.prepare(
        "SELECT COUNT(*) AS n FROM applied_commands WHERE command_id='manual-scope-test'"
      ).get().n,
      0,
      'a transient infra error must never become a terminal ack -- the command must stay retryable'
    );
    assert.equal(
      db.prepare(
        "SELECT COUNT(*) AS n FROM command_ack_outbox WHERE command_id='manual-scope-test'"
      ).get().n,
      0
    );
    assert.equal(failed.errors.length, 1, 'the failure must surface through the generic error path, not be swallowed');
    assert.match(failed.errors[0], /SQLITE_BUSY/);
  } finally {
    db.close();
  }
});

// X2: the GUI STREGA advanced chain (put-strega-timed-auth-fn -> put-strega-advanced-lookup
// -> put-strega-advanced-authorize-fn -> "To Actuator") did bearer auth only for TIMED_ACTION
// OPEN, a real PHYSICAL command per write-strega-expectation's isTimedOpen gate. Under scope
// it reached write-strega-expectation with no actor and was rejected there while this
// chain's own HTTP response (a separate wire) already reported success.
function stregaTimedRequest(userId, username, deveui, body) {
  return {
    req: {
      headers: {
        authorization: makeAuthHeader({ userId, username, secret: AUTH_SECRET }),
      },
      params: { deveui },
    },
    payload: body,
  };
}

const STREGA_TIMED_OPEN_BODY = { action: 'open', unit: 'minutes', amount: 5 };

// Runs the real three-node chain: auth+parse -> the sqlite lookup (executed directly against
// the fixture db, mirroring what the `sqlite` node type would do with msg.topic) ->
// authorize+fanout. Returns either an HTTP-denial msg or the constructed actuatorMsg.
async function runStregaTimedChain(db, userId, username, body, env = ENV) {
  const authResult = await executeFunction(loadNode('put-strega-timed-auth-fn'), {
    msg: stregaTimedRequest(userId, username, VALVE_EUI, body),
    env,
    db,
  });
  if (authResult.result[1]) {
    return { denied: authResult.result[1], actuatorMsg: null };
  }
  const routedMsg = authResult.result[0];
  assert.ok(routedMsg, 'put-strega-timed-auth-fn must route to the lookup on success');
  routedMsg.payload = db.prepare(routedMsg.topic).all();
  const authorizeResult = await executeFunction(loadNode('put-strega-advanced-authorize-fn'), {
    msg: routedMsg,
    env,
    db,
  });
  if (authorizeResult.result[3]) {
    return { denied: authorizeResult.result[3], actuatorMsg: null };
  }
  return { denied: null, actuatorMsg: authorizeResult.result[1] };
}

test('X2: a granted researcher actuates a timed STREGA action with the actor propagated', async () => {
  scopeHelper._resetForTests();
  const db = seedScopedDb(VALVE_EUI);
  try {
    const { denied, actuatorMsg } = await runStregaTimedChain(db, 2, 'res1', STREGA_TIMED_OPEN_BODY);
    assert.equal(denied, null, 'a granted researcher must not be denied');
    assert.ok(actuatorMsg, 'a granted researcher must receive a constructed actuator command');
    assert.equal(actuatorMsg.actor_user_uuid, 'u-res1');
    assert.equal(actuatorMsg._actorUserUuid, 'u-res1');

    const written = await executeValveChain(db, actuatorMsg);
    assert.ok(written.transport && written.transport.result[1], 'the actor must cross authorization, expectation, and transport boundaries');
    assertDownlinkCount(written, 1, 'an authorized timed action must enqueue exactly one physical downlink');
    assert.equal(
      db.prepare('SELECT COUNT(*) AS n FROM valve_actuation_expectations').get().n,
      1
    );
  } finally {
    db.close();
  }
});

test('X2: a revoked claimer is HTTP-denied with no actuator message', async () => {
  scopeHelper._resetForTests();
  const db = seedScopedDb(VALVE_EUI);
  // Reassign z-1 away from res1 (the fixture valve's own devices.user_id stays 2=res1, so the legacy
  // ownership SQL in put-strega-timed-auth-fn still finds the row) and revoke res1's grant
  // to it too (seedScopedDb grants res1 both ownership and an explicit g-1 grant) -- a fresh
  // scope check must still deny it, mirroring the "W1: revocation immediately stops enqueue"
  // pattern used for the primary path.
  db.exec(`
    UPDATE irrigation_zones SET user_id = 1 WHERE id = 1;
    UPDATE user_zone_assignments SET deleted_at = '2026-07-01' WHERE assignment_uuid = 'g-1';
  `);
  try {
    const { denied, actuatorMsg } = await runStregaTimedChain(db, 2, 'res1', STREGA_TIMED_OPEN_BODY);
    assert.equal(actuatorMsg, null, 'a revoked claimer must never receive a constructed actuator command');
    assert.ok(denied, 'a revoked claimer must be denied on the HTTP response');
    assert.equal(denied.statusCode, 404);
  } finally {
    db.close();
  }
});

test('X2: a viewer-role owner is HTTP-denied with no actuator message', async () => {
  scopeHelper._resetForTests();
  const db = seedScopedDb(VALVE_EUI);
  // res1 still owns the fixture valve's zone directly (assertFreshDeviceAccess passes); canMutate is
  // what denies this -- a different throw site than the revoked-grant case above.
  db.exec("UPDATE users SET role = 'viewer' WHERE user_uuid = 'u-res1';");
  try {
    const { denied, actuatorMsg } = await runStregaTimedChain(db, 2, 'res1', STREGA_TIMED_OPEN_BODY);
    assert.equal(actuatorMsg, null, 'a viewer must never receive a constructed actuator command');
    assert.ok(denied, 'a viewer must be denied on the HTTP response');
    assert.equal(denied.statusCode, 403);
  } finally {
    db.close();
  }
});

test('X2: flag-off preserves the legacy bearer-only behavior', async () => {
  scopeHelper._resetForTests();
  const db = seedScopedDb(VALVE_EUI);
  try {
    const { denied, actuatorMsg } = await runStregaTimedChain(
      db, 2, 'res1', STREGA_TIMED_OPEN_BODY, { ...ENV, OSI_SCOPED_ACCESS: '0' }
    );
    assert.equal(denied, null, 'flag-off must not deny the device owner');
    assert.ok(actuatorMsg, 'flag-off must still build the actuator command');
    assert.equal(actuatorMsg.actor_user_uuid, null, 'flag-off never runs the scope block at all, so no actor is set');
    const written = await executeValveChain(db, actuatorMsg, { ...ENV, OSI_SCOPED_ACCESS: '0' });
    assert.ok(written.transport && written.transport.result[1], 'flag-off command must still cross the transport boundary');
    assertDownlinkCount(written, 1, 'a flag-off timed action must enqueue exactly one physical downlink');
  } finally {
    db.close();
  }
});

test('X2: the actor comes only from the verified bearer identity, never from the request body', async () => {
  scopeHelper._resetForTests();
  const db = seedScopedDb(VALVE_EUI);
  try {
    // A spoofed body cannot claim to be a different, more-privileged actor, and cannot
    // smuggle in the R2 system-actuation marker either -- the same invariant proven for the
    // primary path (E3/R2) must hold here too.
    const spoofedBody = Object.assign({}, STREGA_TIMED_OPEN_BODY, {
      actor_user_uuid: 'u-admin',
      _actorUserUuid: 'u-admin',
      _systemActuation: true,
    });
    const { denied, actuatorMsg } = await runStregaTimedChain(db, 2, 'res1', spoofedBody);
    assert.equal(denied, null);
    assert.ok(actuatorMsg);
    assert.equal(
      actuatorMsg.actor_user_uuid,
      'u-res1',
      'the actor must be the bearer-verified identity (res1), never the body-claimed one (admin)'
    );
    assert.equal(actuatorMsg._systemActuation, undefined, 'a body-embedded marker must never survive onto the actuator message');
  } finally {
    db.close();
  }
});

// E3 (Critical): PHYSICAL device commands must require an actor once scoped access is on.
// Before this fix, `if (scopedOn && actorUuid)` skipped the scope check entirely when
// actorUuid was absent -- exactly the shape of a cloud-dispatched command that never
// carried one -- so a revoked user could still actuate a valve via the cloud path.
//
// F121: this fixture's commandId must be cloud-shaped (a positive-integer string,
// matching the cloud's CommandAckEntry.commandId Long) for the queued-ack assertion
// below to mean anything. osi-command-ledger.queueCommandAck's F93 gate
// (isCloudOriginatedCommandId) classifies a non-numeric commandId as a local,
// non-cloud-originated action and deliberately never queues it for cloud delivery --
// so the old 'manual-scope-test' id here (the same shape as a manual GUI/harness
// action) silently produced zero command_ack_outbox rows, desyncing this test from
// the fail-closed rejection it's meant to prove reaches the cloud. See the explicit
// local-id sibling case directly below for the other half of that gate.
test('E3: a scoped physical command without an actor is rejected fail-closed and never actuates', async () => {
  scopeHelper._resetForTests();
  const db = seedScopedDb(VALVE_EUI);
  const cloudCommandId = '900101';
  try {
    const response = await executeValveChain(db, expectationMessage(null, cloudCommandId));
    assert.equal(
      response.transport.result[1],
      null,
      'an actor-less physical command must never reach the downlink builder wired to this node\'s single output'
    );
    assertDownlinkCount(response, 0, 'an actor-less cloud command must produce zero physical downlinks');
    assert.equal(
      db.prepare(
        `SELECT COUNT(*) AS n FROM valve_actuation_expectations WHERE command_id='${cloudCommandId}'`
      ).get().n,
      0,
      'no actuation expectation row may be written -- the command must never actuate'
    );
    const applied = db.prepare(
      `SELECT result, result_detail FROM applied_commands WHERE command_id='${cloudCommandId}'`
    ).get();
    assert.ok(applied, 'a terminal rejection must still be recorded so a replay is recognized');
    assert.equal(applied.result, 'REJECTED_PERMANENT');
    assert.equal(JSON.parse(applied.result_detail).reason, 'scope_actor_required');
    assert.equal(
      db.prepare(
        `SELECT COUNT(*) AS n FROM command_ack_outbox WHERE command_id='${cloudCommandId}'`
      ).get().n,
      1,
      'the rejection must be queued for delivery back to the cloud, not silently dropped'
    );
  } finally {
    db.close();
  }
});

// F93/F121 explicit sibling: the exact same fail-closed rejection, but for a LOCAL
// (non-cloud, non-numeric) commandId -- the shape a manual GUI/harness valve action
// mints on the edge (crypto.randomUUID() fallback), never a cloud-issued integer.
// queueCommandAck's isCloudOriginatedCommandId gate must still record the terminal
// rejection in applied_commands (so a replay of the same local action is recognized),
// but must never queue a command_ack_outbox row for it: the cloud has no way to accept
// a delivery whose commandId it cannot parse as a Long, and queueing it anyway is
// exactly the F93 poison (a permanently-stuck retry loop on the whole ack batch).
test('E3: a scoped physical command without an actor, with a LOCAL commandId, is rejected fail-closed and queues no cloud ack', async () => {
  scopeHelper._resetForTests();
  const db = seedScopedDb(VALVE_EUI);
  const localCommandId = 'manual-scope-test';
  try {
    const response = await executeValveChain(db, expectationMessage(null, localCommandId));
    assert.equal(
      response.transport.result[1],
      null,
      'an actor-less physical command must never reach the downlink builder wired to this node\'s single output'
    );
    assertDownlinkCount(response, 0, 'an actor-less local command must produce zero physical downlinks');
    assert.equal(
      db.prepare(
        `SELECT COUNT(*) AS n FROM valve_actuation_expectations WHERE command_id='${localCommandId}'`
      ).get().n,
      0,
      'no actuation expectation row may be written -- the command must never actuate'
    );
    const applied = db.prepare(
      `SELECT result, result_detail FROM applied_commands WHERE command_id='${localCommandId}'`
    ).get();
    assert.ok(applied, 'a terminal rejection must still be recorded so a replay is recognized');
    assert.equal(applied.result, 'REJECTED_PERMANENT');
    assert.equal(JSON.parse(applied.result_detail).reason, 'scope_actor_required');
    assert.equal(
      db.prepare(
        `SELECT COUNT(*) AS n FROM command_ack_outbox WHERE command_id='${localCommandId}'`
      ).get().n,
      0,
      'F93: a local (non-cloud-numeric) commandId must never produce a command_ack_outbox row'
    );
  } finally {
    db.close();
  }
});

test('E3: a scoped actor with view-only zone access cannot actuate a valve', async () => {
  scopeHelper._resetForTests();
  const db = seedScopedDb(VALVE_EUI);
  try {
    // u-view1 (role 'viewer') is genuinely granted to z-1 (g-2), the fixture valve's zone
    // in -- assertFreshDeviceAccess alone would have let this actor through. Before this
    // fix there was no role check at all on this path, only the device/zone-access check.
    const response = await executeValveChain(db, expectationMessage('u-view1'));
    assert.equal(response.transport.result[1], null, 'a viewer must never actuate a valve, even with real zone access');
    assertDownlinkCount(response, 0, 'a viewer must produce zero physical downlinks');
    assert.equal(
      db.prepare(
        "SELECT COUNT(*) AS n FROM valve_actuation_expectations WHERE command_id='manual-scope-test'"
      ).get().n,
      0
    );
  } finally {
    db.close();
  }
});

test('E3: flag-off preserves the legacy no-actor-required behavior', async () => {
  scopeHelper._resetForTests();
  const db = seedScopedDb(VALVE_EUI);
  try {
    const response = await executeValveChain(db, expectationMessage(null), { ...ENV, OSI_SCOPED_ACCESS: '0' });
    assert.ok(response.transport && response.transport.result[1], 'flag-off must still accept a physical command with no actor at all');
    assertDownlinkCount(response, 1, 'a flag-off physical command must enqueue exactly one downlink');
    assert.equal(
      db.prepare(
        "SELECT COUNT(*) AS n FROM valve_actuation_expectations"
      ).get().n,
      1
    );
  } finally {
    db.close();
  }
});

// R3: the pre-existing missing_or_invalid_expectation_duration branch used to `return msg`
// (pass through to the downlink builder) *before* the scope/actor gate ever ran, so an
// actor-less, duration-less command -- exactly the shape of a real cloud VALVE_COMMAND,
// which carries no duration at all -- skipped E3 entirely instead of being caught by it.
function noDurationExpectationMessage(actorUuid) {
  return {
    actor_user_uuid: actorUuid,
    _actorUserUuid: actorUuid,
    _stregaExpectationCommand: {
      command_type: 'VALVE_COMMAND',
      action: 'OPEN_FOR_DURATION',
      device_eui: VALVE_EUI,
      zone_id: 1,
      command_id: actorUuid ? 'r3-no-duration-with-actor' : 'r3-no-duration-no-actor',
      // deliberately no duration_seconds / duration_minutes anywhere in this object.
    },
    payload: {
      type: 'actuator_command',
      device: { devEui: VALVE_EUI, zone_id: 1 },
      data: { action: 'OPEN_FOR_DURATION' },
    },
  };
}

test('R3: an actor-less, duration-less command is rejected by the actor gate, not passed through', async () => {
  scopeHelper._resetForTests();
  const db = seedScopedDb(VALVE_EUI);
  try {
    const response = await executeValveChain(db, noDurationExpectationMessage(null));
    assert.equal(response.transport.result[1], null, 'must never reach the downlink builder');
    assertDownlinkCount(response, 0, 'an actor-less malformed command must produce zero physical downlinks');
    const applied = db.prepare(
      "SELECT result, result_detail FROM applied_commands WHERE command_id='r3-no-duration-no-actor'"
    ).get();
    assert.ok(applied, 'a terminal rejection must be recorded');
    assert.equal(applied.result, 'REJECTED_PERMANENT');
    assert.equal(
      JSON.parse(applied.result_detail).reason,
      'scope_actor_required',
      'the actor gate must be the one that catches this, proving it now runs before duration parsing'
    );
    assert.equal(
      db.prepare(
        "SELECT COUNT(*) AS n FROM valve_actuation_expectations WHERE command_id='r3-no-duration-no-actor'"
      ).get().n,
      0
    );
  } finally {
    db.close();
  }
});

test('R3: an authorized actor with an invalid/missing duration is rejected under scope, not passed through', async () => {
  scopeHelper._resetForTests();
  const db = seedScopedDb(VALVE_EUI);
  try {
    const response = await executeValveChain(db, noDurationExpectationMessage('u-res1'));
    assert.equal(response.transport.result[1], null, 'must never reach the downlink builder');
    assertDownlinkCount(response, 0, 'an authorized malformed command must produce zero physical downlinks');
    const applied = db.prepare(
      "SELECT result, result_detail FROM applied_commands WHERE command_id='r3-no-duration-with-actor'"
    ).get();
    assert.ok(applied, 'a terminal rejection must be recorded even though the actor was authorized');
    assert.equal(applied.result, 'REJECTED_PERMANENT');
    assert.equal(JSON.parse(applied.result_detail).reason, 'missing_or_invalid_expectation_duration');
  } finally {
    db.close();
  }
});

test('R3: flag-off keeps the legacy invalid-duration pass-through behavior', async () => {
  scopeHelper._resetForTests();
  const db = seedScopedDb(VALVE_EUI);
  try {
    const response = await executeFunction(loadNode('write-strega-expectation'), {
      msg: noDurationExpectationMessage(null),
      env: { ...ENV, OSI_SCOPED_ACCESS: '0' },
      db,
    });
    assert.ok(response.result, 'flag-off must preserve the legacy pass-through for a malformed duration');
    assert.equal(
      db.prepare(
        "SELECT COUNT(*) AS n FROM applied_commands WHERE command_id='r3-no-duration-no-actor'"
      ).get().n,
      0,
      'flag-off never wrote an ack for this branch before and still must not'
    );
  } finally {
    db.close();
  }
});

// R1 (Critical): the cloud embeds the acting user in the command payload
// (cmd.actor_user_uuid), but Route Command built brand-new msg.payload/_stregaExpectationCommand
// shapes for VALVE_COMMAND/OPEN_FOR_DURATION/CLOSE without ever copying it onto the message
// itself, so write-strega-expectation's scope gate never saw it -- every scoped
// cloud-dispatched physical command was rejected scope_actor_required, authorized or not.
// This exercises the real two-node pipeline: Route Command's output feeds directly into
// write-strega-expectation (see test-flows-wiring.js C5 / Route Command wires).
test('R1: a cloud command with actor_user_uuid only in the payload crosses Route Command intact and enforces scope', async () => {
  scopeHelper._resetForTests();
  const db = seedScopedDb(VALVE_EUI);
  db.exec(`
    INSERT INTO user_zone_assignments (
      assignment_uuid, user_uuid, zone_uuid, assigned_by_user_uuid, created_at
    ) VALUES ('g-r1-admin', 'u-admin', 'z-1', 'u-admin', '2026-01-01');
  `);
  function cloudCommandMsg(actorUuid, commandId) {
    return {
      payload: {
        commandType: 'VALVE_COMMAND',
        action: 'OPEN_FOR_DURATION',
        deviceEui: VALVE_EUI,
        duration_minutes: 10,
        commandId,
        actor_user_uuid: actorUuid,
      },
    };
  }
  async function routeThenWrite(actorUuid, commandId) {
    const routed = await executeFunction(loadNode('934bf2bc19a8ce22'), {
      msg: cloudCommandMsg(actorUuid, commandId),
      env: ENV,
      db,
    });
    const routedMsg = routed.result[0];
    assert.ok(routedMsg, 'Route Command must route a VALVE_COMMAND to output 0');
    assert.equal(
      routedMsg._actorUserUuid,
      actorUuid,
      'Route Command must copy the payload actor onto the message itself'
    );
    return executeValveChain(db, routedMsg);
  }
  try {
    // Granted researcher (owns the fixture valve's zone directly): actuates.
    const granted = await routeThenWrite('u-res1', 'r1-granted');
    assert.ok(granted.transport && granted.transport.result[1], 'a granted researcher must reach the transport boundary');
    assertDownlinkCount(granted, 1, 'a granted cloud command must enqueue exactly one physical downlink');
    assert.equal(
      db.prepare("SELECT COUNT(*) AS n FROM valve_actuation_expectations WHERE command_id='r1-granted'").get().n,
      1
    );

    // Revoked claimer: admin was granted z-1 above, then the grant is revoked -- a fresh
    // scope check (not a stale cache) must deny the very next command.
    scopeHelper._resetForTests();
    db.prepare("UPDATE user_zone_assignments SET deleted_at='2026-07-01' WHERE assignment_uuid='g-r1-admin'").run();
    const revoked = await routeThenWrite('u-admin', 'r1-revoked');
    assert.equal(revoked.transport.result[1], null, 'a revoked claimer must not actuate');
    assertDownlinkCount(revoked, 0, 'a revoked cloud claimer must produce zero physical downlinks');
    assert.equal(
      db.prepare("SELECT COUNT(*) AS n FROM valve_actuation_expectations WHERE command_id='r1-revoked'").get().n,
      0
    );

    // Viewer with real zone access (g-2: u-view1 -> z-1): denied by role, not by zone access.
    scopeHelper._resetForTests();
    const viewer = await routeThenWrite('u-view1', 'r1-viewer');
    assert.equal(viewer.transport.result[1], null, 'a viewer must not actuate even with real zone access');
    assertDownlinkCount(viewer, 0, 'a viewer cloud command must produce zero physical downlinks');
    assert.equal(
      db.prepare("SELECT COUNT(*) AS n FROM valve_actuation_expectations WHERE command_id='r1-viewer'").get().n,
      0
    );
  } finally {
    db.close();
  }
});

// R2: the irrigation scheduler dispatches OPEN_FOR_DURATION with no actor at all (it is not
// a user action). Without an exemption, E3 silently drops every automated irrigation
// decision once scoped access is on -- warn, no ack, no expectation, no downlink.
test('R2: a genuine scheduler dispatch (real message-level marker) actuates under scope with no actor', async () => {
  scopeHelper._resetForTests();
  const db = seedScopedDb(VALVE_EUI);
  try {
    const readAt = new Date().toISOString();
    db.exec("INSERT INTO irrigation_schedules(irrigation_zone_id, trigger_metric, threshold_kpa) VALUES (1, 'SWT_1', 20)");
    const decision = await executeFunction(loadNode('5f0d2b7e9b9b1b3a'), {
      msg: {
        _soilClock: { wallMs: Date.now(), uptimeMs: performance.now() },
        zone: {
          zone_id: 1,
          user_id: 2,
          trigger_metric: 'SWT_1',
          threshold_kpa: 20,
          duration_minutes: 10,
          valve_deveui: VALVE_EUI,
          scheduling_mode: 'local',
          enabled_scope_holders: 1,
          last_triggered_at: null,
        },
        payload: [{ mean_kpa: 25, n_points: 5, min_recorded_at: readAt, max_recorded_at: readAt }],
      },
      env: ENV,
      db,
    });
    const actuatorMsg = decision.result[0];
    assert.ok(actuatorMsg, 'the scheduler must dispatch an actuator command for this decision');
    assert.equal(
      actuatorMsg._systemActuation,
      true,
      'the scheduler must set the message-level system-actuation marker immediately before dispatch'
    );

    const written = await executeValveChain(db, actuatorMsg);
    assert.ok(written.transport && written.transport.result[1], 'a genuine scheduler dispatch must actuate even with no actor, under scope');
    assertDownlinkCount(written, 1, 'a scheduler dispatch must enqueue exactly one physical downlink');
    assert.equal(
      db.prepare(
        'SELECT COUNT(*) AS n FROM valve_actuation_expectations'
      ).get().n,
      1
    );
  } finally {
    db.close();
  }
});

test('R2: a payload/body-embedded system-actuation claim is never honored, only the true message-level flag', async () => {
  scopeHelper._resetForTests();
  const db = seedScopedDb(VALVE_EUI);
  try {
    // Every one of these is exactly what an HTTP request body or a cloud command payload
    // could set -- none of them is msg._systemActuation itself, which only the scheduler's
    // own wire ever sets, immediately before dispatch (Route Command always builds a fresh
    // msg from the wire payload; GUI paths are bearer-authenticated and never copy arbitrary
    // client-supplied msg properties onto the outgoing msg).
    const msg = {
      payload: {
        _systemActuation: true,
        type: 'actuator_command',
        device: { devEui: VALVE_EUI, zone_id: 1 },
        data: { action: 'OPEN_FOR_DURATION', duration_minutes: 10, _systemActuation: true },
      },
      body: { _systemActuation: true },
      req: { body: { _systemActuation: true } },
      _stregaExpectationCommand: {
        command_type: 'VALVE_COMMAND',
        action: 'OPEN_FOR_DURATION',
        device_eui: VALVE_EUI,
        zone_id: 1,
        duration_minutes: 10,
        command_id: 'r2-smuggle-attempt',
        _systemActuation: true,
      },
    };
    const response = await executeValveChain(db, msg);
    assert.equal(
      response.transport.result[1],
      null,
      'a payload/body-embedded marker must never exempt the actor requirement'
    );
    assertDownlinkCount(response, 0, 'a forged system marker must produce zero physical downlinks');
    const applied = db.prepare(
      "SELECT result, result_detail FROM applied_commands WHERE command_id='r2-smuggle-attempt'"
    ).get();
    assert.ok(applied, 'a terminal rejection must still be recorded');
    assert.equal(applied.result, 'REJECTED_PERMANENT');
    assert.equal(JSON.parse(applied.result_detail).reason, 'scope_actor_required');
    assert.equal(
      db.prepare(
        "SELECT COUNT(*) AS n FROM valve_actuation_expectations WHERE command_id='r2-smuggle-attempt'"
      ).get().n,
      0
    );
  } finally {
    db.close();
  }
});

test('W2: schedule mutation allows grants, hides foreign zones, and rejects viewers', async () => {
  const db = seedScopedDb(VALVE_EUI);
  try {
    const granted = await executeFunction(loadNode('70fcbea336401bd1'), {
      msg: scopedRequest(
        2,
        'res1',
        'PUT',
        '/api/irrigation-zones/2/schedule',
        { id: '2' },
        { trigger_metric: 'SWT_1', threshold_kpa: 20 }
      ),
      env: ENV,
      db,
    });
    assert.ok(granted.result[0]);
    assert.equal(granted.result[0].actor_user_uuid, 'u-res1');

    scopeHelper._resetForTests();
    const foreign = await executeFunction(loadNode('70fcbea336401bd1'), {
      msg: scopedRequest(
        1,
        'admin1',
        'PUT',
        '/api/irrigation-zones/1/schedule',
        { id: '1' },
        { trigger_metric: 'SWT_1', threshold_kpa: 20 }
      ),
      env: ENV,
      db,
    });
    assert.equal(foreign.result[1].statusCode, 404);

    scopeHelper._resetForTests();
    const viewer = await executeFunction(loadNode('70fcbea336401bd1'), {
      msg: scopedRequest(
        3,
        'view1',
        'PUT',
        '/api/irrigation-zones/1/schedule',
        { id: '1' },
        { trigger_metric: 'SWT_1', threshold_kpa: 20 }
      ),
      env: ENV,
      db,
    });
    assert.equal(viewer.result[1].statusCode, 403);
  } finally {
    db.close();
  }
});

test('W2: disable-all updates only researcher scope and rejects viewers', async () => {
  const db = seedScopedDb(VALVE_EUI);
  db.exec(`
    INSERT INTO irrigation_schedules (
      irrigation_zone_id, trigger_metric, threshold_kpa,
      duration_minutes, enabled, created_at, updated_at
    ) VALUES
      (1, 'SWT_1', 20, 10, 1, '2026-01-01', '2026-01-01'),
      (2, 'SWT_1', 20, 10, 1, '2026-01-01', '2026-01-01');
  `);
  try {
    const response = await executeFunction(loadNode('settings-disable-schedules-fn'), {
      msg: scopedRequest(
        3,
        'view1',
        'POST',
        '/api/irrigation-zones/schedules/disable-all'
      ),
      env: ENV,
      db,
    });
    assert.equal(response.result.statusCode, 403);

    scopeHelper._resetForTests();
    db.prepare(
      "UPDATE user_zone_assignments SET deleted_at='2026-07-01' WHERE assignment_uuid='g-3'"
    ).run();
    const researcher = await executeFunction(loadNode('settings-disable-schedules-fn'), {
      msg: scopedRequest(
        2,
        'res1',
        'POST',
        '/api/irrigation-zones/schedules/disable-all'
      ),
      env: ENV,
      db,
    });
    assert.equal(researcher.result.statusCode, 200);
    assert.equal(
      db.prepare('SELECT enabled FROM irrigation_schedules WHERE irrigation_zone_id=1').get().enabled,
      0
    );
    assert.equal(
      db.prepare('SELECT enabled FROM irrigation_schedules WHERE irrigation_zone_id=2').get().enabled,
      1
    );
  } finally {
    db.close();
  }
});

test('E8: disable-all scopes an admin to owned-plus-granted zones like every other write surface', async () => {
  const db = seedScopedDb(VALVE_EUI);
  db.exec(`
    INSERT INTO irrigation_schedules (
      irrigation_zone_id, trigger_metric, threshold_kpa,
      duration_minutes, enabled, created_at, updated_at
    ) VALUES
      (1, 'SWT_1', 20, 10, 1, '2026-01-01', '2026-01-01'),
      (2, 'SWT_1', 20, 10, 1, '2026-01-01', '2026-01-01');
  `);
  try {
    // admin1 (id 1) owns zone 2 ('z-2') but has no grant to zone 1 ('z-1', owned by
    // res1). Before the fix, admin was exempt from the zone filter entirely and this
    // disabled both zones -- an admin-only fleet-wide bypass every other scoped write
    // surface (zone list, valve actuation) does not have.
    const admin = await executeFunction(loadNode('settings-disable-schedules-fn'), {
      msg: scopedRequest(1, 'admin1', 'POST', '/api/irrigation-zones/schedules/disable-all'),
      env: ENV,
      db,
    });
    assert.equal(admin.result.statusCode, 200);
    assert.equal(
      db.prepare('SELECT enabled FROM irrigation_schedules WHERE irrigation_zone_id=1').get().enabled,
      1,
      'a zone the admin neither owns nor is granted must not be touched'
    );
    assert.equal(
      db.prepare('SELECT enabled FROM irrigation_schedules WHERE irrigation_zone_id=2').get().enabled,
      0,
      "the admin's own zone must still be disabled"
    );
  } finally {
    db.close();
  }
});

test('W2: scheduler query counts enabled scope holders and disables an empty zone', async () => {
  const queryNode = loadNode('a0a61f4b7dca1c2e');
  const querySource = functionSource(queryNode, require('node:path').resolve(__dirname, '../conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red'));
  assert.match(querySource, /enabled_scope_holders/);
  assert.match(querySource, /user_zone_assignments/);

  const db = seedScopedDb(VALVE_EUI);
  try {
    const decision = await executeFunction(loadNode('5f0d2b7e9b9b1b3a'), {
      msg: {
        zone: {
          zone_id: 1,
          user_id: 2,
          trigger_metric: 'SWT_1',
          threshold_kpa: 20,
          duration_minutes: 10,
          enabled_scope_holders: 0,
        },
        payload: [],
      },
      env: ENV,
      db,
    });
    assert.equal(decision.result[0], null);
    assert.match(decision.result[2].topic, /SET enabled = 0/);
  } finally {
    db.close();
  }
});

test('W3: scoped zone creation atomically grants the creator', async () => {
  scopeHelper._resetForTests();
  const db = seedScopedDb(VALVE_EUI);
  try {
    const response = await executeFunction(loadNode('scoped-zone-create-router'), {
      msg: scopedRequest(
        2,
        'res1',
        'POST',
        '/api/irrigation-zones',
        {},
        { name: 'New scoped zone' }
      ),
      env: Object.assign({}, ENV, { DEVICE_EUI: 'A84041ABCDEF0002' }),
      db,
    });
    assert.equal(response.result[1].statusCode, 201);
    const zoneUuid = response.result[1].payload.zone_uuid;
    assert.equal(
      db.prepare(
        'SELECT user_id FROM irrigation_zones WHERE zone_uuid = ?'
      ).get(zoneUuid).user_id,
      2
    );
    const grant = db.prepare(
      'SELECT user_uuid, assigned_by_user_uuid FROM user_zone_assignments WHERE zone_uuid = ? AND deleted_at IS NULL'
    ).get(zoneUuid);
    assert.equal(grant.user_uuid, 'u-res1');
    assert.equal(grant.assigned_by_user_uuid, 'u-res1');

    const viewer = await executeFunction(loadNode('scoped-zone-create-router'), {
      msg: scopedRequest(
        3,
        'view1',
        'POST',
        '/api/irrigation-zones',
        {},
        { name: 'Forbidden zone' }
      ),
      env: ENV,
      db,
    });
    assert.equal(viewer.result[1].statusCode, 403);
  } finally {
    db.close();
  }
});

test('W3: sole-scope-holder delete tombstones grants and preserves detached plots', async () => {
  scopeHelper._resetForTests();
  const db = seedScopedDb(VALVE_EUI);
  db.exec(`
    INSERT INTO irrigation_zones (id, name, user_id, zone_uuid)
    VALUES (10, 'Delete me', 2, 'z-delete');
    INSERT INTO user_zone_assignments (
      assignment_uuid, user_uuid, zone_uuid, assigned_by_user_uuid, created_at
    ) VALUES ('g-delete', 'u-res1', 'z-delete', 'u-res1', '2026-01-01');
    INSERT INTO journal_plots (
      plot_uuid, plot_code, name, zone_uuid, owner_user_uuid
    ) VALUES ('p-delete', 'PD', 'Surviving plot', 'z-delete', 'u-res1');
  `);
  try {
    const response = await executeFunction(loadNode('scoped-zone-delete-router'), {
      msg: scopedRequest(
        2,
        'res1',
        'DELETE',
        '/api/irrigation-zones/10',
        { id: '10' }
      ),
      env: ENV,
      db,
    });
    assert.equal(response.result[1].statusCode, 200);
    assert.ok(
      db.prepare('SELECT deleted_at FROM irrigation_zones WHERE id=10').get().deleted_at
    );
    assert.ok(
      db.prepare(
        "SELECT deleted_at FROM user_zone_assignments WHERE assignment_uuid='g-delete'"
      ).get().deleted_at
    );
    assert.equal(
      db.prepare("SELECT zone_uuid FROM journal_plots WHERE plot_uuid='p-delete'").get().zone_uuid,
      null
    );
  } finally {
    db.close();
  }
});

test('W3: researcher cannot delete a multi-holder zone; admin can', async () => {
  scopeHelper._resetForTests();
  const db = seedScopedDb(VALVE_EUI);
  db.exec(`
    INSERT INTO irrigation_zones (id, name, user_id, zone_uuid)
    VALUES (11, 'Shared zone', 2, 'z-shared');
    INSERT INTO user_zone_assignments (
      assignment_uuid, user_uuid, zone_uuid, assigned_by_user_uuid, created_at
    ) VALUES
      ('g-shared-1', 'u-res1', 'z-shared', 'u-res1', '2026-01-01'),
      ('g-shared-2', 'u-view1', 'z-shared', 'u-res1', '2026-01-01');
  `);
  try {
    const researcher = await executeFunction(loadNode('scoped-zone-delete-router'), {
      msg: scopedRequest(
        2,
        'res1',
        'DELETE',
        '/api/irrigation-zones/11',
        { id: '11' }
      ),
      env: ENV,
      db,
    });
    assert.equal(researcher.result[1].statusCode, 409);
    assert.equal(
      db.prepare('SELECT deleted_at FROM irrigation_zones WHERE id=11').get().deleted_at,
      null
    );

    scopeHelper._resetForTests();
    const admin = await executeFunction(loadNode('scoped-zone-delete-router'), {
      msg: scopedRequest(
        1,
        'admin1',
        'DELETE',
        '/api/irrigation-zones/11',
        { id: '11' }
      ),
      env: ENV,
      db,
    });
    assert.equal(admin.result[1].statusCode, 200);
  } finally {
    db.close();
  }
});

test('W5: registration accepts an optional in-scope zone_id, unassigned for any writer', async () => {
  const db = seedScopedDb(VALVE_EUI);
  try {
    // W3: no zone_id is legal for every mutation-capable role, researcher included.
    const researcherUnassigned = await executeFunction(loadNode('scoped-device-claim-router'), {
      msg: scopedRequest(2, 'res1', 'POST', '/api/devices', {}, {
        deveui: 'NEW1',
        name: 'New sensor',
        type_id: 'DRAGINO_LSN50',
      }),
      env: ENV,
      db,
    });
    assert.ok(researcherUnassigned.result[0], 'a researcher may register without a zone (W3)');
    assert.equal(researcherUnassigned.result[0]._deviceZoneId, null);

    scopeHelper._resetForTests();
    const adminUnassigned = await executeFunction(loadNode('scoped-device-claim-router'), {
      msg: scopedRequest(1, 'admin1', 'POST', '/api/devices', {}, {
        deveui: 'NEW2',
        name: 'New sensor',
        type_id: 'DRAGINO_LSN50',
      }),
      env: ENV,
      db,
    });
    assert.equal(adminUnassigned.result[0]._deviceZoneId, null);

    scopeHelper._resetForTests();
    const inScope = await executeFunction(loadNode('scoped-device-claim-router'), {
      msg: scopedRequest(2, 'res1', 'POST', '/api/devices', {}, {
        deveui: 'NEW3',
        name: 'Scoped sensor',
        type_id: 'DRAGINO_LSN50',
        zone_id: 1,
      }),
      env: ENV,
      db,
    });
    assert.equal(inScope.result[0]._deviceZoneId, 1);

    scopeHelper._resetForTests();
    const outOfScope = await executeFunction(loadNode('scoped-device-claim-router'), {
      msg: scopedRequest(1, 'admin1', 'POST', '/api/devices', {}, {
        deveui: 'NEW4',
        name: 'Foreign sensor',
        type_id: 'DRAGINO_LSN50',
        zone_id: 1,
      }),
      env: ENV,
      db,
    });
    assert.equal(outOfScope.result[1].statusCode, 404);

    scopeHelper._resetForTests();
    const unknownZone = await executeFunction(loadNode('scoped-device-claim-router'), {
      msg: scopedRequest(2, 'res1', 'POST', '/api/devices', {}, {
        deveui: 'NEW5',
        name: 'Ghost zone',
        type_id: 'DRAGINO_LSN50',
        zone_id: 999,
      }),
      env: ENV,
      db,
    });
    assert.equal(unknownZone.result[1].statusCode, 404);

    scopeHelper._resetForTests();
    const badZone = await executeFunction(loadNode('scoped-device-claim-router'), {
      msg: scopedRequest(2, 'res1', 'POST', '/api/devices', {}, {
        deveui: 'NEW6',
        name: 'Bad zone',
        type_id: 'DRAGINO_LSN50',
        zone_id: 'not-a-number',
      }),
      env: ENV,
      db,
    });
    assert.equal(badZone.result[1].statusCode, 400);

    scopeHelper._resetForTests();
    const viewer = await executeFunction(loadNode('scoped-device-claim-router'), {
      msg: scopedRequest(3, 'view1', 'POST', '/api/devices', {}, {
        deveui: 'NEW7',
        name: 'Viewer sensor',
        type_id: 'DRAGINO_LSN50',
        zone_id: 1,
      }),
      env: ENV,
      db,
    });
    assert.equal(viewer.result[1].statusCode, 403);
  } finally {
    db.close();
  }
});

test('W5: flag-off registration ignores the scoped claim router', async () => {
  const db = seedScopedDb(VALVE_EUI);
  try {
    const response = await executeFunction(loadNode('scoped-device-claim-router'), {
      msg: scopedRequest(2, 'res1', 'POST', '/api/devices', {}, {
        deveui: 'NEW8',
        name: 'Flag-off sensor',
        type_id: 'DRAGINO_LSN50',
        zone_id: 1,
      }),
      env: { AUTH_TOKEN_SECRET: ENV.AUTH_TOKEN_SECRET, OSI_SCOPED_ACCESS: '0' },
      db,
    });
    assert.ok(response.result[0], 'flag-off must pass the message through untouched');
    assert.equal(response.result[0]._deviceZoneId, undefined);
  } finally {
    db.close();
  }
});

test('W4: a foreign existing device is hidden before claim or reassignment', async () => {
  const db = seedScopedDb(VALVE_EUI);
  try {
    const claim = await executeFunction(loadNode('scoped-device-claim-router'), {
      msg: scopedRequest(1, 'admin1', 'POST', '/api/devices', {}, {
        deveui: 'DENDRO1',
        name: 'Tree 1',
        type_id: 'DRAGINO_LSN50',
        zone_id: 2,
      }),
      env: ENV,
      db,
    });
    assert.equal(claim.result[1].statusCode, 404);
    assert.deepEqual(claim.result[1].payload, { message: 'Device not found' });

    scopeHelper._resetForTests();
    const assignment = await executeFunction(loadNode('scoped-device-assign-router'), {
      msg: scopedRequest(
        1,
        'admin1',
        'PUT',
        '/api/irrigation-zones/2/devices/DENDRO1',
        { id: '2', deveui: 'DENDRO1' }
      ),
      env: ENV,
      db,
    });
    assert.equal(assignment.result[1].statusCode, 409);
    assert.equal(assignment.result[1].payload.current_zone_id, 1);
    assert.equal(assignment.result[1].payload.current_zone_name, 'Z One');
  } finally {
    db.close();
  }
});

test('P7: assignment only takes unassigned devices and names the conflict', async () => {
  const db = seedScopedDb(VALVE_EUI);
  db.exec(`
    INSERT INTO devices (
      deveui, name, type_id, user_id, irrigation_zone_id, sync_version, created_at, updated_at
    ) VALUES
      ('UNASSIGNED1', 'Fresh LSN50', 'DRAGINO_LSN50', 1, NULL, 0, '2026-01-01', '2026-01-01');
  `);
  try {
    // DENDRO1 already lives in zone 1: assigning it to zone 2 is a 409, not a move.
    const conflict = await executeFunction(loadNode('scoped-device-assign-router'), {
      msg: scopedRequest(
        2,
        'res1',
        'PUT',
        '/api/irrigation-zones/2/devices/DENDRO1',
        { id: '2', deveui: 'DENDRO1' }
      ),
      env: ENV,
      db,
    });
    assert.equal(conflict.result[1].statusCode, 409);
    assert.equal(conflict.result[1].payload.current_zone_id, 1);
    assert.equal(conflict.result[1].payload.current_zone_name, 'Z One');
    assert.equal(
      db.prepare("SELECT irrigation_zone_id FROM devices WHERE deveui='DENDRO1'").get()
        .irrigation_zone_id,
      1,
      'a conflicting assign must not move the device'
    );

    // An unassigned device assigns cleanly and bumps sync_version (P11).
    scopeHelper._resetForTests();
    const assigned = await executeFunction(loadNode('scoped-device-assign-router'), {
      msg: scopedRequest(
        2,
        'res1',
        'PUT',
        '/api/irrigation-zones/2/devices/UNASSIGNED1',
        { id: '2', deveui: 'UNASSIGNED1' }
      ),
      env: ENV,
      db,
    });
    assert.equal(assigned.result[1].statusCode, 200);
    assert.equal(
      db.prepare("SELECT irrigation_zone_id FROM devices WHERE deveui='UNASSIGNED1'").get()
        .irrigation_zone_id,
      2
    );
    // The insert trigger normalizes a new row from 0 to 1; assignment bumps it again.
    assert.equal(
      db.prepare("SELECT sync_version FROM devices WHERE deveui='UNASSIGNED1'").get().sync_version,
      2
    );

    // W4: unassign, then assign — the explicit move.
    scopeHelper._resetForTests();
    const removed = await executeFunction(loadNode('scoped-device-unassign-router'), {
      msg: scopedRequest(
        2,
        'res1',
        'DELETE',
        '/api/irrigation-zones/1/devices/DENDRO1',
        { id: '1', deveui: 'DENDRO1' }
      ),
      env: ENV,
      db,
    });
    assert.equal(removed.result[1].statusCode, 200);

    scopeHelper._resetForTests();
    const reassigned = await executeFunction(loadNode('scoped-device-assign-router'), {
      msg: scopedRequest(
        2,
        'res1',
        'PUT',
        '/api/irrigation-zones/2/devices/DENDRO1',
        { id: '2', deveui: 'DENDRO1' }
      ),
      env: ENV,
      db,
    });
    assert.equal(reassigned.result[1].statusCode, 200);
    assert.equal(
      db.prepare("SELECT irrigation_zone_id FROM devices WHERE deveui='DENDRO1'").get()
        .irrigation_zone_id,
      2
    );
  } finally {
    db.close();
    scopeHelper._resetForTests();
  }
});

test('E11: assigning an already assigned device to the same zone is accepted', async () => {
  const db = seedScopedDb(VALVE_EUI);
  try {
    const response = await executeFunction(loadNode('scoped-device-assign-router'), {
      msg: scopedRequest(
        2,
        'res1',
        'PUT',
        '/api/irrigation-zones/1/devices/DENDRO1',
        { id: '1', deveui: 'DENDRO1' }
      ),
      env: ENV,
      db,
    });
    assert.equal(response.result[1].statusCode, 202);
    assert.equal(response.result[1].payload.irrigation_zone_id, 1);
  } finally {
    db.close();
    scopeHelper._resetForTests();
  }
});

test('P7: assignment keeps its role and target-zone write gates', async () => {
  const db = seedScopedDb(VALVE_EUI);
  db.exec(`
    INSERT INTO devices (
      deveui, name, type_id, user_id, irrigation_zone_id, created_at, updated_at
    ) VALUES
      ('UNASSIGNED1', 'Fresh LSN50', 'DRAGINO_LSN50', 1, NULL, '2026-01-01', '2026-01-01');
  `);
  try {
    const viewer = await executeFunction(loadNode('scoped-device-assign-router'), {
      msg: scopedRequest(
        3,
        'view1',
        'PUT',
        '/api/irrigation-zones/1/devices/UNASSIGNED1',
        { id: '1', deveui: 'UNASSIGNED1' }
      ),
      env: ENV,
      db,
    });
    assert.equal(viewer.result[1].statusCode, 403);

    scopeHelper._resetForTests();
    const foreignZone = await executeFunction(loadNode('scoped-device-assign-router'), {
      msg: scopedRequest(
        1,
        'admin1',
        'PUT',
        '/api/irrigation-zones/1/devices/UNASSIGNED1',
        { id: '1', deveui: 'UNASSIGNED1' }
      ),
      env: ENV,
      db,
    });
    assert.equal(foreignZone.result[1].statusCode, 404, 'admin1 has no write scope on zone 1');

    scopeHelper._resetForTests();
    const missingDevice = await executeFunction(loadNode('scoped-device-assign-router'), {
      msg: scopedRequest(
        2,
        'res1',
        'PUT',
        '/api/irrigation-zones/1/devices/NOPE',
        { id: '1', deveui: 'NOPE' }
      ),
      env: ENV,
      db,
    });
    assert.equal(missingDevice.result[1].statusCode, 404);
  } finally {
    db.close();
    scopeHelper._resetForTests();
  }
});

test('W4: device delete and weather-zone replacement enforce fresh scope', async () => {
  const db = seedScopedDb(VALVE_EUI);
  try {
    const foreignDelete = await executeFunction(loadNode('scoped-device-delete-router'), {
      msg: scopedRequest(
        1,
        'admin1',
        'DELETE',
        '/api/devices/DENDRO1',
        { deveui: 'DENDRO1' }
      ),
      env: ENV,
      db,
    });
    assert.equal(foreignDelete.result[1].statusCode, 404);

    scopeHelper._resetForTests();
    const weather = await executeFunction(loadNode('scoped-weather-zone-assign-router'), {
      msg: scopedRequest(
        2,
        'res1',
        'PUT',
        '/api/devices/WX1/zone-assignments',
        { deveui: 'WX1' },
        { zone_ids: [1, 2] }
      ),
      env: ENV,
      db,
    });
    assert.equal(weather.result[1].statusCode, 200);
    assert.deepEqual(weather.result[1].payload.zone_ids, [1, 2]);

    scopeHelper._resetForTests();
    const viewer = await executeFunction(loadNode('scoped-weather-zone-assign-router'), {
      msg: scopedRequest(
        3,
        'view1',
        'PUT',
        '/api/devices/WX1/zone-assignments',
        { deveui: 'WX1' },
        { zone_ids: [1] }
      ),
      env: ENV,
      db,
    });
    assert.equal(viewer.result[1].statusCode, 403);
  } finally {
    db.close();
  }
});

const DEVICE_CONFIG_ROUTES = [
  ['PUT', '/dendro'],
  ['PUT', '/temp'],
  ['PUT', '/reference-tree'],
  ['PUT', '/lsn50/mode'],
  ['PUT', '/lsn50/interval'],
  ['PUT', '/kiwi/interval'],
  ['POST', '/kiwi/temperature-humidity/enable'],
  ['PUT', '/strega/interval'],
  ['PUT', '/lsn50/interrupt-mode'],
  ['PUT', '/lsn50/5v-warmup'],
  ['PUT', '/strega/model'],
  ['PUT', '/strega/timed-action'],
  ['PUT', '/strega/magnet'],
  ['PUT', '/strega/partial-opening'],
  ['PUT', '/strega/flushing'],
  ['PUT', '/rain-gauge'],
  ['PUT', '/flow-meter'],
  ['PUT', '/soil-moisture-depths'],
  ['PUT', '/chameleon'],
  ['PUT', '/dendro-config'],
  ['POST', '/dendro-baseline/reset'],
  ['POST', '/chameleon/refresh-calibration'],
  ['PUT', '/chameleon/depth'],
  ['POST', '/sdi12/identify'],
  ['PUT', '/sdi12/config'],
  ['PUT', '/watermark/calibration'],
  ['DELETE', '/watermark/calibration'],
];

test('W5: every device-config route fresh-checks write scope', async () => {
  const db = seedScopedDb(VALVE_EUI);
  try {
    for (const [index, [method, suffix]] of DEVICE_CONFIG_ROUTES.entries()) {
      scopeHelper._resetForTests();
      const path = `/api/devices/DENDRO1${suffix}`;
      const allowed = await executeFunction(loadNode('scoped-device-config-guard'), {
        msg: scopedRequest(
          2,
          'res1',
          method,
          path,
          { deveui: 'DENDRO1' }
        ),
        env: ENV,
        db,
      });
      assert.equal(allowed.result[index].actor_user_uuid, 'u-res1', `${method} ${suffix}`);
      assert.equal(
        allowed.result.filter(Boolean).length,
        1,
        `${method} ${suffix} uses one legacy output`
      );

      scopeHelper._resetForTests();
      const foreignAdmin = await executeFunction(loadNode('scoped-device-config-guard'), {
        msg: scopedRequest(
          1,
          'admin1',
          method,
          path,
          { deveui: 'DENDRO1' }
        ),
        env: ENV,
        db,
      });
      assert.equal(
        foreignAdmin.result.at(-1).statusCode,
        404,
        `${method} ${suffix} does not give admins a scope bypass`
      );

      scopeHelper._resetForTests();
      const viewer = await executeFunction(loadNode('scoped-device-config-guard'), {
        msg: scopedRequest(
          3,
          'view1',
          method,
          path,
          { deveui: 'DENDRO1' }
        ),
        env: ENV,
        db,
      });
      assert.equal(viewer.result.at(-1).statusCode, 403, `${method} ${suffix} rejects viewers`);
    }
  } finally {
    db.close();
  }
});

test('SDI-12 recipe actions follow device scope and owner routing', async () => {
  const db = seedScopedDb(VALVE_EUI);
  const deveui = 'A840410000000132';
  const guard = loadNode('scoped-device-config-guard');
  const auth = loadNode('sdi12-config-auth-fn');
  try {
    db.prepare("UPDATE devices SET deveui = ?, type_id = 'DRAGINO_SDI12' WHERE deveui = 'DENDRO1'").run(deveui);
    for (const [action, output] of [['apply', 1], ['rollback', 2]]) {
      const entry = loadNode('sdi12-recipe-' + action + '-http');
      assert.deepEqual(entry.wires, [[guard.id]]);
      // mode, actor, zone, device owner, expected HTTP error (0 means forwarded)
      for (const [mode, id, zone, owner, error, disabled = false] of [
        ['0', 3, 1, 3, 403],
        ['0', null, 1, 2, 401],
        ['0', 1, 1, 2, 404],
        ['0', 2, 2, 1, 404],
        ['0', 2, 1, 2, 403, true],
        ['0', 2, 1, 2, 0],
        ['1', null, 1, 2, 401],
        ['1', 3, 1, 3, 403],
        ['1', 2, 1, 2, 403, true],
        ['1', 1, 1, 2, 404],
        ['1', 2, null, 2, 0],
        ['1', 1, null, 2, 0],
        ['1', 2, null, 1, 404],
        ['1', 2, 1, 2, 0],
        ['1', 2, 2, 1, 0],
      ]) {
        scopeHelper._resetForTests();
        db.prepare('UPDATE devices SET irrigation_zone_id = ?, user_id = ? WHERE deveui = ?')
          .run(zone, owner, deveui);
        db.prepare('UPDATE users SET disabled_at = ? WHERE id = 2').run(disabled ? '2026-01-02' : null);
        const env = { ...ENV, OSI_SCOPED_ACCESS: mode };
        const actor = db.prepare('SELECT username, user_uuid FROM users WHERE id = ?').get(id);
        const msg = scopedRequest(id, actor?.username, 'POST', entry.url.replace(':deveui', deveui), { deveui });
        if (!id) delete msg.req.headers.authorization;
        const label = JSON.stringify({ action, mode, id, zone, owner, disabled });
        let scopeLoads = 0;
        const osiLibModules = { get scope() { scopeLoads++; return scopeHelper; } };
        const { result } = await executeFunction(guard, { msg, env, db, osiLibModules });
        assert.equal(result.length, guard.wires.length, label);
        assert.equal(result.filter(Boolean).length, 1, label);
        if (mode === '0') assert.equal(scopeLoads, 0, label);
        if (mode === '1' && error) {
          assert.equal(result[27]?.statusCode, error, label);
          continue;
        }
        assert.ok(result[24], label);
        const routed = await executeFunction(auth, { msg: result[24], env, db, osiLibModules });
        if (mode === '0') assert.equal(scopeLoads, 0, label);
        assert.equal(routed.result.filter(Boolean).length, 1, label);
        if (error) assert.equal(routed.result[3]?.statusCode, error, label);
        else {
          assert.equal(routed.result[output]?.actor_user_uuid, actor.user_uuid, label);
          assert.equal(routed.result[output]?.deviceRow.deveui, deveui, label);
        }
      }
    }
  } finally {
    db.close();
  }
});

test('IB1: denied SDI-12 config cannot write, authorized config does write', async () => {
  const db = seedScopedDb(VALVE_EUI);
  const deveui = 'AABBCCDDEEFF0001';
  try {
    db.prepare(
      `INSERT INTO devices (
         deveui, name, type_id, user_id, irrigation_zone_id,
         created_at, updated_at, sdi12_probe_profile
       ) VALUES (?, ?, 'DRAGINO_SDI12', ?, ?, ?, ?, ?)`
    ).run(deveui, 'Scoped SDI-12 test', 2, 1, '2026-01-01', '2026-01-01', 'GENERIC_VWC');
    const guard = loadNode('scoped-device-config-guard');
    const configAuth = loadNode('sdi12-config-auth-fn');
    const configAction = loadNode('sdi12-config-action-fn');

    scopeHelper._resetForTests();
    const denied = await executeFunction(guard, {
      msg: scopedRequest(
        3,
        'view1',
        'PUT',
        `/api/devices/${deveui}/sdi12/config`,
        { deveui },
        { probe_profile: 'HYDRASCOUT' }
      ),
      env: ENV,
      db,
    });
    assert.equal(denied.result.at(-1).statusCode, 403);
    // Guards against a routeTable/wires misalignment reintroducing the exact
    // bug fixed alongside this guard extension (AgroLink 853c1b3584): a stray
    // duplicate output branch that let a denied request's msg still reach
    // sdi12-config-auth-fn on some other output index.
    const denialWireTarget = guard.wires[27] && guard.wires[27][0];
    if (denialWireTarget === 'sdi12-config-auth-fn') {
      const bypass = await executeFunction(configAuth, {
        msg: denied.result[27],
        env: ENV,
        db,
      });
      await executeFunction(configAction, { msg: bypass.result[0], env: ENV, db });
    }
    assert.equal(
      db.prepare('SELECT sdi12_probe_profile FROM devices WHERE deveui = ?').get(deveui).sdi12_probe_profile,
      'GENERIC_VWC',
      'scope denial must leave the SDI-12 profile unchanged'
    );

    scopeHelper._resetForTests();
    const allowed = await executeFunction(guard, {
      msg: scopedRequest(
        2,
        'res1',
        'PUT',
        `/api/devices/${deveui}/sdi12/config`,
        { deveui },
        { probe_profile: 'HYDRASCOUT' }
      ),
      env: ENV,
      db,
    });
    const authorized = await executeFunction(configAuth, {
      msg: allowed.result[24],
      env: ENV,
      db,
    });
    const saved = await executeFunction(configAction, {
      msg: authorized.result[0],
      env: ENV,
      db,
    });
    assert.equal(saved.result.payload.probe_profile, 'HYDRASCOUT');
    assert.equal(
      db.prepare('SELECT sdi12_probe_profile FROM devices WHERE deveui = ?').get(deveui).sdi12_probe_profile,
      'HYDRASCOUT',
      'authorized SDI-12 config must persist the selected profile'
    );
  } finally {
    db.close();
  }
});

test('IB1: an unassigned SDI-12 node can be configured only by its owner or an admin', async () => {
  const db = seedScopedDb(VALVE_EUI);
  const deveui = 'AABBCCDDEEFF0002';
  try {
    db.prepare(
      `INSERT INTO devices (
         deveui, name, type_id, user_id, irrigation_zone_id,
         created_at, updated_at, sdi12_probe_profile
       ) VALUES (?, ?, 'DRAGINO_SDI12', ?, NULL, ?, ?, ?)`
    ).run(deveui, 'Unassigned SDI-12 test', 2, '2026-01-01', '2026-01-01', 'GENERIC_VWC');
    const guard = loadNode('scoped-device-config-guard');

    for (const [userId, username, expectedUuid] of [
      [2, 'res1', 'u-res1'],
      [1, 'admin1', 'u-admin'],
    ]) {
      scopeHelper._resetForTests();
      const allowed = await executeFunction(guard, {
        msg: scopedRequest(
          userId,
          username,
          'PUT',
          `/api/devices/${deveui}/sdi12/config`,
          { deveui },
          { probe_profile: 'TENSIOMARK' }
        ),
        env: ENV,
        db,
      });
      assert.equal(allowed.result[24].actor_user_uuid, expectedUuid, username);
      assert.equal(allowed.result.filter(Boolean).length, 1, username);
    }

    scopeHelper._resetForTests();
    const viewer = await executeFunction(guard, {
      msg: scopedRequest(
        3,
        'view1',
        'PUT',
        `/api/devices/${deveui}/sdi12/config`,
        { deveui },
        { probe_profile: 'TENSIOMARK' }
      ),
      env: ENV,
      db,
    });
    assert.equal(viewer.result.at(-1).statusCode, 403);
    assert.equal(viewer.result.filter(Boolean).length, 1);
  } finally {
    db.close();
  }
});

test('IB1: a researcher cannot configure an unassigned SDI-12 node owned by someone else', async () => {
  const db = seedScopedDb(VALVE_EUI);
  const deveui = 'AABBCCDDEEFF0003';
  try {
    // Owned by the admin, in no zone: res1's zone assignments grant nothing here.
    db.prepare(
      `INSERT INTO devices (
         deveui, name, type_id, user_id, irrigation_zone_id,
         created_at, updated_at, sdi12_probe_profile
       ) VALUES (?, ?, 'DRAGINO_SDI12', ?, NULL, ?, ?, ?)`
    ).run(deveui, 'Unassigned SDI-12 other owner', 1, '2026-01-01', '2026-01-01', 'GENERIC_VWC');
    scopeHelper._resetForTests();
    const denied = await executeFunction(loadNode('scoped-device-config-guard'), {
      msg: scopedRequest(
        2,
        'res1',
        'PUT',
        `/api/devices/${deveui}/sdi12/config`,
        { deveui },
        { probe_profile: 'GENERIC_VWC' }
      ),
      env: ENV,
      db,
    });
    // No device access at all: the guard answers 404 rather than reveal the node.
    assert.equal(denied.result.at(-1).statusCode, 404);
    assert.equal(denied.result.filter(Boolean).length, 1);
    assert.equal(denied.result[24], null);
  } finally {
    db.close();
  }
});

test('W5: flag-off device-config routing preserves each legacy branch', async () => {
  const db = seedScopedDb(VALVE_EUI);
  try {
    for (const [index, [method, suffix]] of DEVICE_CONFIG_ROUTES.entries()) {
      const path = `/api/devices/DENDRO1${suffix}`;
      const response = await executeFunction(loadNode('scoped-device-config-guard'), {
        msg: scopedRequest(
          2,
          'res1',
          method,
          path,
          { deveui: 'DENDRO1' }
        ),
        env: { ...ENV, OSI_SCOPED_ACCESS: '0' },
        db,
      });
      assert.equal(response.result[index].req.path, path);
      assert.equal(response.result.filter(Boolean).length, 1);
    }
  } finally {
    db.close();
  }
});

// #450: the four sensor flag routes (PUT /dendro, /temp, /rain-gauge,
// /flow-meter). Scoped, a caller the guard authorized changes the device
// whoever claimed it; a request that changes no row answers 404 in both flag
// states. The chain follows the real wiring: guard, auth node, the sqlite node
// (rows of `db.all(msg.topic)`, as node-red-node-sqlite does) and the node the
// sqlite node is wired to.
const SENSOR_FLAG_ROUTES = [
  { suffix: '/dendro', auth: 'put-dendro-auth-fn', column: 'dendro_enabled' },
  { suffix: '/temp', auth: 'put-temp-auth-fn', column: 'temp_enabled' },
  { suffix: '/rain-gauge', auth: 'put-rain-gauge-auth-fn', column: 'rain_gauge_enabled' },
  { suffix: '/flow-meter', auth: 'put-flow-meter-auth-fn', column: 'flow_meter_enabled' },
];

async function runSensorFlagAuth(db, route, msg, env) {
  const auth = await executeFunction(loadNode(route.auth), { msg, env, db });
  if (!auth.result[0]) return auth.result[1];
  const sqliteNode = loadNode(loadNode(route.auth).wires[0][0]);
  assert.equal(sqliteNode.type, 'sqlite', `${route.auth} feeds a sqlite node`);
  const query = auth.result[0];
  // node-sqlite3 rows are plain objects; node:sqlite's have a null prototype.
  query.payload = db.prepare(query.topic).all().map((row) => ({ ...row }));
  const response = await executeFunction(loadNode(sqliteNode.wires[0][0]), { msg: query, env, db });
  return response.result;
}

async function putSensorFlag(db, route, userId, username, deveui, enabled, env = ENV) {
  scopeHelper._resetForTests();
  const guard = loadNode('scoped-device-config-guard');
  const index = guard.wires.findIndex((out) => out[0] === route.auth);
  assert.notEqual(index, -1, `${route.auth} is a guard output`);
  const guarded = await executeFunction(guard, {
    msg: scopedRequest(userId, username, 'PUT', `/api/devices/${deveui}${route.suffix}`, { deveui }, { enabled }),
    env,
    db,
  });
  if (!guarded.result[index]) return guarded.result.at(-1);
  return runSensorFlagAuth(db, route, guarded.result[index], env);
}

function deviceFlag(db, deveui, column) {
  return db.prepare(`SELECT ${column} AS value, sync_version FROM devices WHERE deveui = ?`).get(deveui);
}

test('#450: a granted researcher sets each sensor flag on a device another account claimed', async () => {
  // DENDRO2 is claimed by admin1 and sits in zone 2; res1 holds grant g-3 on zone 2.
  const db = seedScopedDb(VALVE_EUI);
  try {
    for (const route of SENSOR_FLAG_ROUTES) {
      const before = deviceFlag(db, 'DENDRO2', route.column);
      const on = await putSensorFlag(db, route, 2, 'res1', 'DENDRO2', true);
      assert.equal(on.statusCode, 200, route.suffix);
      assert.deepEqual(on.payload, { [route.column]: 1 }, route.suffix);
      const after = deviceFlag(db, 'DENDRO2', route.column);
      assert.equal(after.value, 1, `${route.suffix} changes the row`);
      assert.equal(after.sync_version, (before.sync_version || 0) + 1, `${route.suffix} bumps sync_version`);

      const off = await putSensorFlag(db, route, 2, 'res1', 'DENDRO2', false);
      assert.equal(off.statusCode, 200, route.suffix);
      assert.deepEqual(off.payload, { [route.column]: 0 }, route.suffix);
      assert.equal(deviceFlag(db, 'DENDRO2', route.column).value, 0, `${route.suffix} clears the flag`);
    }
  } finally {
    db.close();
  }
});

test('#450: a granted admin sets each sensor flag on a device another account claimed', async () => {
  // DENDRO1 is claimed by res1 in zone 1; the grant below gives admin1 zone 1.
  const db = seedScopedDb(VALVE_EUI);
  try {
    db.exec(`INSERT INTO user_zone_assignments (assignment_uuid, user_uuid, zone_uuid, created_at)
             VALUES ('g-450-admin', 'u-admin', 'z-1', '2026-01-01')`);
    for (const route of SENSOR_FLAG_ROUTES) {
      const response = await putSensorFlag(db, route, 1, 'admin1', 'DENDRO1', true);
      assert.equal(response.statusCode, 200, route.suffix);
      assert.deepEqual(response.payload, { [route.column]: 1 }, route.suffix);
      assert.equal(deviceFlag(db, 'DENDRO1', route.column).value, 1, `${route.suffix} changes the row`);
    }
  } finally {
    db.close();
  }
});

test('#450: scoped, callers without write access change nothing', async () => {
  const db = seedScopedDb(VALVE_EUI);
  try {
    for (const route of SENSOR_FLAG_ROUTES) {
      // view1 holds a grant on zone 1 but a viewer role; admin1 holds no grant on zone 1.
      const viewer = await putSensorFlag(db, route, 3, 'view1', 'DENDRO1', true);
      assert.equal(viewer.statusCode, 403, route.suffix);
      const foreign = await putSensorFlag(db, route, 1, 'admin1', 'DENDRO1', true);
      assert.equal(foreign.statusCode, 404, route.suffix);
      const unknown = await putSensorFlag(db, route, 2, 'res1', 'A840410000000001', true);
      assert.equal(unknown.statusCode, 404, route.suffix);
      assert.equal(deviceFlag(db, 'DENDRO1', route.column).value, 0, `${route.suffix} leaves the row`);
    }
  } finally {
    db.close();
  }
});

test('#450: scoped, the owner filter stays on a message the guard did not authorize', async () => {
  // Straight into the auth node, no msg.actor_user_uuid: res1 does not own DENDRO2.
  const db = seedScopedDb(VALVE_EUI);
  try {
    for (const route of SENSOR_FLAG_ROUTES) {
      const msg = scopedRequest(2, 'res1', 'PUT', `/api/devices/DENDRO2${route.suffix}`, { deveui: 'DENDRO2' }, { enabled: true });
      scopeHelper._resetForTests();
      const response = await runSensorFlagAuth(db, route, msg, ENV);
      assert.equal(response.statusCode, 404, route.suffix);
      assert.equal(deviceFlag(db, 'DENDRO2', route.column).value, 0, `${route.suffix} leaves the row`);
    }
  } finally {
    db.close();
  }
});

test('#450: scoped, a device row gone after the guard decision answers 404', async () => {
  const db = seedScopedDb(VALVE_EUI);
  try {
    for (const route of SENSOR_FLAG_ROUTES) {
      db.exec(`INSERT INTO devices (deveui, name, type_id, user_id, irrigation_zone_id, created_at, updated_at)
               VALUES ('A840410000000045', 'Gone', 'DRAGINO_LSN50', 1, 2, '2026-01-01', '2026-01-01')`);
      scopeHelper._resetForTests();
      const guard = loadNode('scoped-device-config-guard');
      const index = guard.wires.findIndex((out) => out[0] === route.auth);
      const guarded = await executeFunction(guard, {
        msg: scopedRequest(2, 'res1', 'PUT', `/api/devices/A840410000000045${route.suffix}`, { deveui: 'A840410000000045' }, { enabled: true }),
        env: ENV,
        db,
      });
      assert.ok(guarded.result[index], `${route.suffix} passes the guard`);
      db.exec("DELETE FROM devices WHERE deveui = 'A840410000000045'");
      const response = await runSensorFlagAuth(db, route, guarded.result[index], ENV);
      assert.equal(response.statusCode, 404, route.suffix);
      assert.deepEqual(response.payload, { message: 'Device not found' }, route.suffix);
    }
  } finally {
    db.close();
  }
});

test('#450: flag-off, a request whose owner filter matches no row answers 404', async () => {
  const db = seedScopedDb(VALVE_EUI);
  const flagOff = { ...ENV, OSI_SCOPED_ACCESS: '0' };
  try {
    for (const route of SENSOR_FLAG_ROUTES) {
      // res1 did not claim DENDRO2; user 99 is an account that does not exist.
      const notOwner = await putSensorFlag(db, route, 2, 'res1', 'DENDRO2', true, flagOff);
      assert.equal(notOwner.statusCode, 404, route.suffix);
      const noAccount = await putSensorFlag(db, route, 99, 'gone', 'DENDRO1', true, flagOff);
      assert.equal(noAccount.statusCode, 404, route.suffix);
      assert.equal(deviceFlag(db, 'DENDRO2', route.column).value, 0, `${route.suffix} leaves DENDRO2`);
      assert.equal(deviceFlag(db, 'DENDRO1', route.column).value, 0, `${route.suffix} leaves DENDRO1`);
    }
  } finally {
    db.close();
  }
});

test('#450: flag-off, the owner still sets each sensor flag', async () => {
  const db = seedScopedDb(VALVE_EUI);
  const flagOff = { ...ENV, OSI_SCOPED_ACCESS: '0' };
  try {
    for (const route of SENSOR_FLAG_ROUTES) {
      const response = await putSensorFlag(db, route, 2, 'res1', 'DENDRO1', true, flagOff);
      assert.equal(response.statusCode, 200, route.suffix);
      assert.deepEqual(response.payload, { [route.column]: 1 }, route.suffix);
      assert.equal(deviceFlag(db, 'DENDRO1', route.column).value, 1, `${route.suffix} changes the row`);
    }
  } finally {
    db.close();
  }
});

const ZONE_CONFIG_ROUTES = [
  ['PUT', '/api/irrigation-zones/1/timezone', { zone_id: '1' }],
  ['PUT', '/api/irrigation-zones/1/location', { zone_id: '1' }],
  ['PUT', '/api/irrigation-zones/1/config', { zone_id: '1' }],
  ['POST', '/api/irrigation-zones/1/calibration', { id: '1' }],
  ['PUT', '/api/irrigation-zones/1/rain-source', { zone_id: '1' }],
];

test('W7: every zone-config route fresh-checks scope and records the actor', async () => {
  const db = seedScopedDb(VALVE_EUI);
  try {
    for (const [index, [method, path, params]] of ZONE_CONFIG_ROUTES.entries()) {
      scopeHelper._resetForTests();
      const allowed = await executeFunction(loadNode('scoped-zone-config-guard'), {
        msg: scopedRequest(2, 'res1', method, path, params),
        env: ENV,
        db,
      });
      assert.equal(allowed.result[index].actor_user_uuid, 'u-res1');
      assert.equal(allowed.result[index]._scopedZoneOwnerId, 2);
      assert.equal(allowed.flowState.actor_user_uuid, 'u-res1');

      scopeHelper._resetForTests();
      const foreignAdmin = await executeFunction(loadNode('scoped-zone-config-guard'), {
        msg: scopedRequest(1, 'admin1', method, path, params),
        env: ENV,
        db,
      });
      assert.equal(foreignAdmin.result.at(-1).statusCode, 404);

      scopeHelper._resetForTests();
      const viewer = await executeFunction(loadNode('scoped-zone-config-guard'), {
        msg: scopedRequest(3, 'view1', method, path, params),
        env: ENV,
        db,
      });
      assert.equal(viewer.result.at(-1).statusCode, 403);
    }
  } finally {
    db.close();
  }
});

test('W7: a grantee reaches the legacy zone write as the resource owner', async () => {
  const db = seedScopedDb(VALVE_EUI);
  try {
    const guarded = await executeFunction(loadNode('scoped-zone-config-guard'), {
      msg: scopedRequest(
        2,
        'res1',
        'PUT',
        '/api/irrigation-zones/2/location',
        { zone_id: '2' },
        { latitude: 47.1, longitude: 8.2 }
      ),
      env: ENV,
      db,
    });
    assert.equal(guarded.result[1]._scopedZoneOwnerId, 1);
    const written = await executeFunction(loadNode('dendro-location-fn'), {
      msg: guarded.result[1],
      env: ENV,
      db,
    });
    assert.equal(written.result.statusCode, 200);
    const zone = db.prepare(
      'SELECT latitude,longitude FROM irrigation_zones WHERE id=2'
    ).get();
    assert.equal(zone.latitude, 47.1);
    assert.equal(zone.longitude, 8.2);
  } finally {
    db.close();
  }
});

async function adminApi(db, userId, username, method, path, params = {}, body = {}) {
  scopeHelper._resetForTests();
  return executeFunction(loadNode('scoped-admin-account-router'), {
    msg: scopedRequest(userId, username, method, path, params, body),
    env: { ...ENV, DEVICE_EUI: '0016C001F1000001' },
    db,
  });
}

test('W8: admin account CRUD omits hashes and protects the last enabled admin', async () => {
  const db = seedScopedDb(VALVE_EUI);
  try {
    const created = await adminApi(
      db,
      1,
      'admin1',
      'POST',
      '/api/users',
      {},
      { username: 'research2', password: 'temporary-pass', role: 'researcher' }
    );
    assert.equal(created.result.statusCode, 201);
    const userUuid = created.result.payload.user_uuid;

    const listed = await adminApi(db, 1, 'admin1', 'GET', '/api/users');
    assert.equal(listed.result.statusCode, 200);
    assert.ok(listed.result.payload.users.some((user) => user.user_uuid === userUuid));
    assert.ok(
      listed.result.payload.users.every(
        (user) => !Object.prototype.hasOwnProperty.call(user, 'password_hash')
      )
    );

    const reset = await adminApi(
      db,
      1,
      'admin1',
      'POST',
      `/api/users/${userUuid}/password-reset`,
      { uuid: userUuid },
      { password: 'new-temporary-pass' }
    );
    assert.deepEqual(reset.result.payload, { success: true });

    const promoted = await adminApi(
      db,
      1,
      'admin1',
      'PUT',
      `/api/users/${userUuid}/role`,
      { uuid: userUuid },
      { role: 'viewer' }
    );
    assert.equal(promoted.result.statusCode, 200);
    assert.equal(
      db.prepare('SELECT role FROM users WHERE user_uuid=?').get(userUuid).role,
      'viewer'
    );

    const disabledResearcher = await adminApi(
      db,
      1,
      'admin1',
      'PUT',
      `/api/users/${userUuid}/disabled`,
      { uuid: userUuid },
      { disabled: true }
    );
    assert.equal(disabledResearcher.result.statusCode, 200);

    const lastAdmin = await adminApi(
      db,
      1,
      'admin1',
      'PUT',
      '/api/users/u-admin/disabled',
      { uuid: 'u-admin' },
      { disabled: true }
    );
    assert.equal(lastAdmin.result.statusCode, 409);
    assert.equal(
      db.prepare("SELECT disabled_at FROM users WHERE user_uuid='u-admin'").get().disabled_at,
      null
    );
  } finally {
    db.close();
  }
});

test('W8: serialized admin disable attempts leave at least one enabled admin', async () => {
  const db = seedScopedDb(VALVE_EUI);
  try {
    const created = await adminApi(
      db,
      1,
      'admin1',
      'POST',
      '/api/users',
      {},
      { username: 'admin2', password: 'temporary-pass', role: 'admin' }
    );
    const admin2Uuid = created.result.payload.user_uuid;
    const first = await adminApi(
      db,
      1,
      'admin1',
      'PUT',
      `/api/users/${admin2Uuid}/disabled`,
      { uuid: admin2Uuid },
      { disabled: true }
    );
    assert.equal(first.result.statusCode, 200);
    const second = await adminApi(
      db,
      1,
      'admin1',
      'PUT',
      '/api/users/u-admin/disabled',
      { uuid: 'u-admin' },
      { disabled: true }
    );
    assert.equal(second.result.statusCode, 409);
    assert.equal(
      db.prepare(
        "SELECT COUNT(*) AS count FROM users WHERE role='admin' AND disabled_at IS NULL"
      ).get().count,
      1
    );
  } finally {
    db.close();
  }
});

test('W8: zone and plot grants invalidate into the next resolved scope', async () => {
  const db = seedScopedDb(VALVE_EUI);
  const scopedDb = facadeDb(db);
  try {
    const zoneGrant = await adminApi(
      db,
      1,
      'admin1',
      'POST',
      '/api/grants/zone',
      {},
      { user_uuid: 'u-view1', zone_uuid: 'z-2' }
    );
    assert.equal(zoneGrant.result.statusCode, 201);
    let resolved = await scopeHelper.resolveScope(scopedDb, 'u-view1', { scopedMode: true });
    assert.ok(resolved.zoneUuids.has('z-2'));
    const zoneAssignment = zoneGrant.result.payload.assignment_uuid;
    const zoneDelete = await adminApi(
      db,
      1,
      'admin1',
      'DELETE',
      `/api/grants/zone/${zoneAssignment}`,
      { assignmentUuid: zoneAssignment }
    );
    assert.equal(zoneDelete.result.statusCode, 200);
    resolved = await scopeHelper.resolveScope(scopedDb, 'u-view1', { scopedMode: true });
    assert.ok(!resolved.zoneUuids.has('z-2'));

    const plotGrant = await adminApi(
      db,
      1,
      'admin1',
      'POST',
      '/api/grants/plot',
      {},
      { user_uuid: 'u-view1', plot_uuid: 'p-2' }
    );
    assert.equal(plotGrant.result.statusCode, 201);
    resolved = await scopeHelper.resolveScope(scopedDb, 'u-view1', { scopedMode: true });
    assert.ok(resolved.plotUuids.has('p-2'));
    const plotAssignment = plotGrant.result.payload.assignment_uuid;
    await adminApi(
      db,
      1,
      'admin1',
      'DELETE',
      `/api/grants/plot/${plotAssignment}`,
      { assignmentUuid: plotAssignment }
    );
    resolved = await scopeHelper.resolveScope(scopedDb, 'u-view1', { scopedMode: true });
    assert.ok(!resolved.plotUuids.has('p-2'));
  } finally {
    db.close();
  }
});

test('E7: a missing zone_uuid on a grant POST is a 400, not a stringified-undefined 404', async () => {
  const db = seedScopedDb(VALVE_EUI);
  try {
    // Before the fix, `String(isZoneGrant ? body.zone_uuid : body.plot_uuid || '')`
    // parsed as `isZoneGrant ? body.zone_uuid : (body.plot_uuid || '')`: a missing
    // body.zone_uuid on a zone grant became the literal string 'undefined', which then
    // failed the resource lookup and was misreported as "User or resource not found" (404)
    // instead of a validation error.
    const missingZoneUuid = await adminApi(
      db, 1, 'admin1', 'POST', '/api/grants/zone', {}, { user_uuid: 'u-view1' }
    );
    assert.equal(missingZoneUuid.result.statusCode, 400);

    const missingPlotUuid = await adminApi(
      db, 1, 'admin1', 'POST', '/api/grants/plot', {}, { user_uuid: 'u-view1' }
    );
    assert.equal(missingPlotUuid.result.statusCode, 400);

    // A genuinely nonexistent resource (uuid supplied, but no such row) must still 404.
    const nonexistentZone = await adminApi(
      db, 1, 'admin1', 'POST', '/api/grants/zone', {},
      { user_uuid: 'u-view1', zone_uuid: 'z-does-not-exist' }
    );
    assert.equal(nonexistentZone.result.statusCode, 404);
  } finally {
    db.close();
  }
});

test('W8: every account and grant endpoint rejects non-admins', async () => {
  const db = seedScopedDb(VALVE_EUI);
  const endpoints = [
    ['GET', '/api/users', {}],
    ['POST', '/api/users', {}],
    ['POST', '/api/users/u-view1/password-reset', { uuid: 'u-view1' }],
    ['PUT', '/api/users/u-view1/role', { uuid: 'u-view1' }],
    ['PUT', '/api/users/u-view1/disabled', { uuid: 'u-view1' }],
    ['POST', '/api/grants/zone', {}],
    ['DELETE', '/api/grants/zone/g-1', { assignmentUuid: 'g-1' }],
    ['POST', '/api/grants/plot', {}],
    ['DELETE', '/api/grants/plot/g-plot', { assignmentUuid: 'g-plot' }],
  ];
  try {
    for (const [method, path, params] of endpoints) {
      const response = await adminApi(db, 2, 'res1', method, path, params);
      assert.equal(response.result.statusCode, 403, `${method} ${path}`);
    }
  } finally {
    db.close();
  }
});

// E6: every mutation gate used a `role === 'viewer'` DENYLIST. A role value that is
// neither 'viewer' nor a recognized writer (a corrupted column, a hand-edited row, a
// future role SQLite's own CHECK should have rejected but a caller must not assume)
// fell through as write-capable. The fix is an ALLOWLIST (scope.canMutate). Simulate a
// corrupted role by bypassing the users.role CHECK the same way a direct SQLite edit on
// a live Pi could, and prove every gate now fails closed while reads remain unaffected.
function corruptRole(db, userUuid, role) {
  db.exec('PRAGMA ignore_check_constraints = ON;');
  db.prepare('UPDATE users SET role = ? WHERE user_uuid = ?').run(role, userUuid);
  db.exec('PRAGMA ignore_check_constraints = OFF;');
  assert.equal(
    db.prepare('SELECT role FROM users WHERE user_uuid = ?').get(userUuid).role,
    role,
    'test setup: the corrupted role must actually be persisted'
  );
}

test('E6: an unrecognized role fails closed on every mutation gate while reads stay scope-governed', async () => {
  const db = seedScopedDb(VALVE_EUI);
  corruptRole(db, 'u-res1', 'gibberish');
  try {
    // Reads are ungated by role entirely -- they must behave exactly per zone/plot scope,
    // not be denied just because the role column is corrupted.
    scopeHelper._resetForTests();
    const devicesResponse = await executeFunction(loadNode('get-devices-query'), {
      msg: { payload: [{ id: 2 }], authUserId: 2 },
      env: ENV,
      db,
    });
    const devices = db.prepare(devicesResponse.result[0].topic).all();
    assert.deepEqual(devices.map((row) => row.deveui).sort(), [VALVE_EUI, 'DENDRO1', 'DENDRO2', 'WX1']);

    scopeHelper._resetForTests();
    const schedule = await executeFunction(loadNode('70fcbea336401bd1'), {
      msg: scopedRequest(
        2, 'res1', 'PUT', '/api/irrigation-zones/2/schedule', { id: '2' },
        { trigger_metric: 'SWT_1', threshold_kpa: 20 }
      ),
      env: ENV,
      db,
    });
    assert.equal(schedule.result[1].statusCode, 403, 'schedule mutation');

    scopeHelper._resetForTests();
    const disableAll = await executeFunction(loadNode('settings-disable-schedules-fn'), {
      msg: scopedRequest(2, 'res1', 'POST', '/api/irrigation-zones/schedules/disable-all'),
      env: ENV,
      db,
    });
    assert.equal(disableAll.result.statusCode, 403, 'disable-all schedules');

    scopeHelper._resetForTests();
    const zoneCreate = await executeFunction(loadNode('scoped-zone-create-router'), {
      msg: scopedRequest(2, 'res1', 'POST', '/api/irrigation-zones', {}, { name: 'Blocked zone' }),
      env: Object.assign({}, ENV, { DEVICE_EUI: 'A84041ABCDEF0002' }),
      db,
    });
    assert.equal(zoneCreate.result[1].statusCode, 403, 'zone create');

    scopeHelper._resetForTests();
    const zoneDelete = await executeFunction(loadNode('scoped-zone-delete-router'), {
      msg: scopedRequest(2, 'res1', 'DELETE', '/api/irrigation-zones/1', { id: '1' }),
      env: ENV,
      db,
    });
    assert.equal(zoneDelete.result[1].statusCode, 403, 'zone delete');

    scopeHelper._resetForTests();
    const deviceClaim = await executeFunction(loadNode('scoped-device-claim-router'), {
      msg: scopedRequest(2, 'res1', 'POST', '/api/devices', {}, {
        deveui: 'NEWROLE1', name: 'Blocked sensor', type_id: 'DRAGINO_LSN50',
      }),
      env: ENV,
      db,
    });
    assert.equal(deviceClaim.result[1].statusCode, 403, 'device claim');

    scopeHelper._resetForTests();
    const deviceAssign = await executeFunction(loadNode('scoped-device-assign-router'), {
      msg: scopedRequest(2, 'res1', 'PUT', '/api/irrigation-zones/2/devices/DENDRO1', { id: '2', deveui: 'DENDRO1' }),
      env: ENV,
      db,
    });
    assert.equal(deviceAssign.result[1].statusCode, 403, 'device assign');

    scopeHelper._resetForTests();
    const deviceUnassign = await executeFunction(loadNode('scoped-device-unassign-router'), {
      msg: scopedRequest(2, 'res1', 'DELETE', '/api/irrigation-zones/1/devices/DENDRO1', { id: '1', deveui: 'DENDRO1' }),
      env: ENV,
      db,
    });
    assert.equal(deviceUnassign.result[1].statusCode, 403, 'device unassign');

    scopeHelper._resetForTests();
    const deviceDelete = await executeFunction(loadNode('scoped-device-delete-router'), {
      msg: scopedRequest(2, 'res1', 'DELETE', '/api/devices/DENDRO1', { deveui: 'DENDRO1' }),
      env: ENV,
      db,
    });
    assert.equal(deviceDelete.result[1].statusCode, 403, 'device delete');

    scopeHelper._resetForTests();
    const weatherZones = await executeFunction(loadNode('scoped-weather-zone-assign-router'), {
      msg: scopedRequest(2, 'res1', 'PUT', '/api/devices/WX1/zone-assignments', { deveui: 'WX1' }, { zone_ids: [1] }),
      env: ENV,
      db,
    });
    assert.equal(weatherZones.result[1].statusCode, 403, 'weather zone assignment');

    for (const [method, suffix] of DEVICE_CONFIG_ROUTES) {
      scopeHelper._resetForTests();
      const response = await executeFunction(loadNode('scoped-device-config-guard'), {
        msg: scopedRequest(2, 'res1', method, `/api/devices/DENDRO1${suffix}`, { deveui: 'DENDRO1' }),
        env: ENV,
        db,
      });
      assert.equal(response.result.at(-1).statusCode, 403, `device-config ${method} ${suffix}`);
    }

    for (const [method, path, params] of ZONE_CONFIG_ROUTES) {
      scopeHelper._resetForTests();
      const response = await executeFunction(loadNode('scoped-zone-config-guard'), {
        msg: scopedRequest(2, 'res1', method, path, params),
        env: ENV,
        db,
      });
      assert.equal(response.result.at(-1).statusCode, 403, `zone-config ${method} ${path}`);
    }

    scopeHelper._resetForTests();
    const cancelValve = await executeFunction(loadNode('cancel-strega-actuation-fn'), {
      msg: {
        req: {
          headers: {
            authorization: makeAuthHeader({ userId: 2, username: 'res1', secret: AUTH_SECRET }),
          },
          params: { deveui: VALVE_EUI },
        },
        payload: {},
      },
      env: ENV,
      db,
    });
    assert.equal(cancelValve.result.statusCode, 403, 'cancel STREGA actuation');
  } finally {
    db.close();
  }
});

const REGISTER_ENV = {
  AUTH_TOKEN_SECRET: AUTH_SECRET,
  OSI_SCOPED_ACCESS: '1',
  DEVICE_EUI: '0016C001F1000001',
  CHIRPSTACK_APP_SENSORS: 'app-sensors',
  CHIRPSTACK_APP_ACTUATORS: 'app-actuators',
  CHIRPSTACK_PROFILE_KIWI: 'profile-kiwi',
  CHIRPSTACK_PROFILE_LSN50: 'profile-lsn50',
  CHIRPSTACK_PROFILE_STREGA: 'profile-strega',
};

const REGISTER_APPKEY = 'AABBCCDDEEFF00112233445566778899';

const DEVICE_POST_ENV = {
  DEVICE_EUI: '0016C001F1000001',
  CHIRPSTACK_APP_SENSORS: 'app-sensors',
  CHIRPSTACK_APP_ACTUATORS: 'app-actuators',
  CHIRPSTACK_PROFILE_LSN50: 'profile-lsn50',
  CHIRPSTACK_PROFILE_STREGA: 'profile-strega',
};

async function applyDevicePost(db, deveui, zoneId, userId) {
  const row = db.prepare(
    'SELECT d.*, vs.strega_generation '
      + 'FROM devices d LEFT JOIN valve_settings vs ON vs.device_eui = d.deveui WHERE d.deveui = ?'
  ).get(deveui);
  const result = await executeFunction(loadNode('post-devices-insert'), {
    msg: {
      payload: [row],
      ...(zoneId === undefined ? {} : { _deviceZoneId: zoneId }),
    },
    env: DEVICE_POST_ENV,
    flowState: {
      new_device_user_id: userId == null ? row.user_id : userId,
      new_device_deveui: row.deveui,
      new_device_name: row.deveui + ' repost',
      new_device_type: row.type_id,
      new_device_appkey: REGISTER_APPKEY,
    },
    db,
  });
  return result;
}

function fakeChirpstackLib(tracker = { provisionCalls: 0 }) {
  return {
    createProvisioningClientFromEnv: () => ({
      ensureDeviceProvisioned: async (registration) => {
        tracker.provisionCalls += 1;
        if (typeof tracker.beforeReturn === 'function') await tracker.beforeReturn(registration);
        return {
        devEui: registration.devEui,
        deviceAction: 'created',
        keysAction: 'created',
        keysVerified: true,
        };
      },
      close: () => {},
    }),
  };
}

function registerCommand(devEui, extras = {}) {
  return {
    payload: {
      commandType: 'REGISTER_DEVICE',
      commandId: 'cmd-' + devEui,
      params: Object.assign({
        devEui,
        name: 'Cloud sensor ' + devEui,
      deviceType: 'DRAGINO_LSN50',
      appKey: REGISTER_APPKEY,
        userUuid: 'u-res1',
      }, extras),
    },
  };
}

async function applyRegister(db, devEui, extras, beforeReturn, { valveModules = valveControl, noValveHelper = false, noTransaction = false } = {}) {
  const tracker = { provisionCalls: 0, beforeReturn };
  const base = facadeDb(db);
  const noTx = { get: base.get, all: base.all, run: base.run, close: base.close };
  const response = await executeFunction(loadNode('cs-reg-cloud-fn'), {
    msg: registerCommand(devEui, extras),
    env: REGISTER_ENV,
    db,
    osiLibModules: { 'osi-valve-control': valveModules },
    libOverrides: {
      chirpstack: fakeChirpstackLib(tracker),
      ...(noTransaction ? { osiDb: { Database: function Database() { return noTx; } } } : {}),
      ...(noValveHelper ? { osiLib: { require: () => ({ ok: false, error: 'missing valve helper' }) } } : {}),
    },
  });
  response.provisionCalls = tracker.provisionCalls;
  return response;
}

async function prepareScopedValveLifecycle(db, deviceEui = '0016C001F1000001') {
  const facade = facadeDb(db);
  await valveStore.upsertSettings(facade, deviceEui, { strega_generation: 'GEN1' });
  return facade.transaction((tx) => valvePush.prepareLifecycleClearRevisionTx(tx, {
    deviceEui, generation: 'GEN1', reason: 'test_unclaim', now: '2026-10-19T12:00:00.000Z',
  }));
}

async function applyLocalValveRegistration(db, { deviceEui = '0016C001F1000001', beforeReturn, valveModules = valveControl, noValveHelper = false, noTransaction = false } = {}) {
  const prepared = await applyDevicePost(db, deviceEui, undefined, 2);
  assert.ok(prepared.result && prepared.result[0], 'local registration preparation must continue to ChirpStack');
  const tracker = { provisionCalls: 0, beforeReturn };
  const base = facadeDb(db);
  const noTx = { get: base.get, all: base.all, run: base.run, close: base.close };
  const libOverrides = {
    chirpstack: fakeChirpstackLib(tracker),
    ...(noTransaction ? { osiDb: { Database: function Database() { return noTx; } } } : {}),
    ...(noValveHelper ? { osiLib: { require: () => ({ ok: false, error: 'missing valve helper' }) } } : {}),
  };
  const response = await executeFunction(loadNode('cs-register-device-fn'), {
    msg: prepared.result[0], env: DEVICE_POST_ENV, db,
    osiLibModules: { 'osi-valve-control': valveModules }, libOverrides,
  });
  response.provisionCalls = tracker.provisionCalls;
  return response;
}

const REGISTER_ENV_FLAG_OFF = Object.assign({}, REGISTER_ENV, { OSI_SCOPED_ACCESS: '0' });

async function applyRegisterFlagOff(db, devEui, extras) {
  return executeFunction(loadNode('cs-reg-cloud-fn'), {
    msg: registerCommand(devEui, extras),
    env: REGISTER_ENV_FLAG_OFF,
    db,
    libOverrides: { chirpstack: fakeChirpstackLib() },
  });
}

function seedLifecycleClaimTarget(db) {
  db.prepare(
    "INSERT INTO devices (deveui, name, type_id, user_id, irrigation_zone_id, sync_version, created_at, updated_at) " +
      "VALUES (?, 'Lifecycle valve', 'STREGA_VALVE', NULL, NULL, 1, '2026-01-01', '2026-01-01')"
  ).run('0016C001F1000001');
}

function lifecycleControl(db, deviceEui = '0016C001F1000001') {
  const row = db.prepare('SELECT conditional_control_json FROM valve_settings WHERE device_eui=?').get(deviceEui);
  return row && row.conditional_control_json ? JSON.parse(row.conditional_control_json) : null;
}

test('6b2a: decoded local STREGA claim invalidates an existing pending lifecycle clear', async () => {
  const db = seedScopedDb();
  try {
    seedLifecycleClaimTarget(db);
    await prepareScopedValveLifecycle(db);
    const response = await applyLocalValveRegistration(db);
    assert.ok(response.result[0], 'local registration should continue after the guarded write');
    assert.equal(response.provisionCalls, 1);
    assert.equal(db.prepare("SELECT user_id FROM devices WHERE deveui='0016C001F1000001'").get().user_id, 2);
    assert.equal(lifecycleControl(db).mode, 'FIXED');
  } finally {
    db.close();
  }
});

test('6b2a: decoded cloud STREGA claim invalidates an existing pending lifecycle clear', async () => {
  const db = seedScopedDb();
  try {
    seedLifecycleClaimTarget(db);
    await prepareScopedValveLifecycle(db);
    const response = await applyRegister(db, '0016C001F1000001', {
      cloudUserId: 2002,
      userUuid: 'u-res1',
      deviceType: 'STREGA_VALVE',
    });
    const ack = response.result[0].specialAck;
    assert.equal(ack.result, 'SUCCESS');
    assert.equal(response.provisionCalls, 1);
    assert.equal(db.prepare("SELECT user_id FROM devices WHERE deveui='0016C001F1000001'").get().user_id, 2);
    assert.equal(lifecycleControl(db).mode, 'FIXED');
  } finally {
    db.close();
  }
});

test('6b2a: local and cloud STREGA claims fail closed when the writer or transaction facade is missing', async () => {
  for (const failure of ['local-helper', 'local-transaction', 'cloud-helper', 'cloud-transaction']) {
    const db = seedScopedDb();
    try {
      seedLifecycleClaimTarget(db);
      await prepareScopedValveLifecycle(db);
      const response = failure === 'local-helper'
        ? await applyLocalValveRegistration(db, { noValveHelper: true })
        : failure === 'local-transaction'
          ? await applyLocalValveRegistration(db, { noTransaction: true })
          : failure === 'cloud-helper'
            ? await applyRegister(db, '0016C001F1000001', {
              cloudUserId: 2002, userUuid: 'u-res1', deviceType: 'STREGA_VALVE',
            }, undefined, { noValveHelper: true })
            : await applyRegister(db, '0016C001F1000001', {
              cloudUserId: 2002, userUuid: 'u-res1', deviceType: 'STREGA_VALVE',
            }, undefined, { noTransaction: true });
      const failed = failure.startsWith('local-') ? response.result[1] : response.result[0].specialAck;
      assert.equal(failure.startsWith('local-') ? failed.statusCode : failed.result, failure.startsWith('local-') ? 500 : 'FAILED', failure);
      const detail = failure.startsWith('local-') ? response.result[1].payload : failed;
      assert.match(JSON.stringify(detail), /strega_writer_unavailable|writer unavailable/i, failure);
      assert.equal(db.prepare("SELECT user_id FROM devices WHERE deveui='0016C001F1000001'").get().user_id, null, failure);
      assert.equal(lifecycleControl(db).mode, 'LIFECYCLE_CLEAR', failure);
    } finally {
      db.close();
    }
  }
});

test('6b2a: local and cloud STREGA claims reject ownership changes while provisioning waits', async () => {
  for (const path of ['local', 'cloud']) {
    const db = seedScopedDb();
    try {
      seedLifecycleClaimTarget(db);
      await prepareScopedValveLifecycle(db);
      const beforeReturn = async () => {
        db.prepare("UPDATE devices SET user_id=1, sync_version=sync_version+1 WHERE deveui='0016C001F1000001'").run();
      };
      const response = path === 'local'
        ? await applyLocalValveRegistration(db, { beforeReturn })
        : await applyRegister(db, '0016C001F1000001', {
          cloudUserId: 2002, userUuid: 'u-res1', deviceType: 'STREGA_VALVE',
        }, beforeReturn);
      const failed = path === 'local' ? response.result[1] : response.result[0].specialAck;
      assert.equal(path === 'local' ? failed.statusCode : failed.result, path === 'local' ? 500 : 'FAILED', path);
      assert.match(JSON.stringify(path === 'local' ? failed.payload : failed), /claim_state_changed/i, path);
      assert.equal(db.prepare("SELECT user_id FROM devices WHERE deveui='0016C001F1000001'").get().user_id, 1, path);
      assert.equal(lifecycleControl(db).mode, 'LIFECYCLE_CLEAR', path);
    } finally {
      db.close();
    }
  }
});

test('6b2a: local and cloud STREGA claims reject authorization changes while provisioning waits', async () => {
  for (const path of ['local', 'cloud']) {
    const db = seedScopedDb();
    try {
      seedLifecycleClaimTarget(db);
      await prepareScopedValveLifecycle(db);
      const beforeReturn = async () => {
        db.prepare("UPDATE users SET disabled_at='2026-10-19T12:01:00.000Z' WHERE id=2").run();
      };
      const response = path === 'local'
        ? await applyLocalValveRegistration(db, { beforeReturn })
        : await applyRegister(db, '0016C001F1000001', {
          cloudUserId: 2002, userUuid: 'u-res1', deviceType: 'STREGA_VALVE',
        }, beforeReturn);
      const failed = path === 'local' ? response.result[1] : response.result[0].specialAck;
      assert.equal(path === 'local' ? failed.statusCode : failed.result, path === 'local' ? 500 : 'FAILED', path);
      assert.match(JSON.stringify(path === 'local' ? failed.payload : failed), /claim_authorization_changed/i, path);
      assert.equal(db.prepare("SELECT user_id FROM devices WHERE deveui='0016C001F1000001'").get().user_id, null, path);
      assert.equal(lifecycleControl(db).mode, 'LIFECYCLE_CLEAR', path);
    } finally {
      db.close();
    }
  }
});

test('E6: re-posting an assigned device without zone_id preserves its zone', async () => {
  const db = seedScopedDb(VALVE_EUI);
  try {
    const response = await applyDevicePost(db, 'DENDRO1');
    assert.ok(response.result[0]);
    assert.match(response.result[0].topic, /irrigation_zone_id\s*=\s*COALESCE\(irrigation_zone_id, NULL\)/);
    assert.equal(db.prepare("SELECT irrigation_zone_id FROM devices WHERE deveui='DENDRO1'").get().irrigation_zone_id, 1);
  } finally {
    db.close();
  }
});

test('E6: re-posting an assigned device into another zone is rejected without moving it', async () => {
  const db = seedScopedDb(VALVE_EUI);
  try {
    scopeHelper._resetForTests();
    const response = await executeFunction(loadNode('scoped-device-claim-router'), {
      msg: scopedRequest(2, 'res1', 'POST', '/api/devices', {}, {
        deveui: 'DENDRO1',
        zone_id: 2,
      }),
      env: ENV,
      db,
    });
    assert.equal(response.result[1].statusCode, 409);
    assert.equal(response.result[1].payload.current_zone_id, 1);
    assert.equal(response.result[1].payload.current_zone_name, 'Z One');
    assert.equal(db.prepare("SELECT irrigation_zone_id FROM devices WHERE deveui='DENDRO1'").get().irrigation_zone_id, 1);
  } finally {
    db.close();
    scopeHelper._resetForTests();
  }
});

test('E6: re-posting an assigned device into the same zone is idempotent', async () => {
  const db = seedScopedDb(VALVE_EUI);
  try {
    const response = await applyDevicePost(db, 'DENDRO1', 1);
    assert.ok(response.result[0]);
    assert.match(response.result[0].topic, /irrigation_zone_id\s*=\s*COALESCE\(irrigation_zone_id, 1\)/);
  } finally {
    db.close();
  }
});

test('E7: deleting a zone unassigns members claimed by other users', async () => {
  const db = seedScopedDb(VALVE_EUI);
  db.exec(`
    INSERT INTO devices (
      deveui, name, type_id, user_id, irrigation_zone_id, created_at, updated_at
    ) VALUES ('OTHER1', 'Other user sensor', 'DRAGINO_LSN50', 1, 1, '2026-01-01', '2026-01-01');
  `);
  try {
    const response = await executeFunction(loadNode('delete-zone-unassign'), {
      msg: {
        _msgid: 'msgid-e7',
        osi: { request: { v: 1, kind: 'zone_delete', requestId: 'msgid-e7', actorId: 2, zoneId: 1 } },
        payload: [{ id: 1, zone_uuid: 'z-1', sync_version: 1 }],
      },
      env: DEVICE_POST_ENV,
      db,
    });
    const mutation = response.result[1] || response.result[0];
    if (response.result[0]) db.exec(response.result[0].topic);
    else assert.equal(mutation.statusCode, 200);
    assert.equal(db.prepare("SELECT irrigation_zone_id FROM devices WHERE deveui='DENDRO1'").get().irrigation_zone_id, null);
    assert.equal(db.prepare("SELECT irrigation_zone_id FROM devices WHERE deveui='OTHER1'").get().irrigation_zone_id, null);
  } finally {
    db.close();
  }
});

test('E7: assignment conflicts identify a soft-deleted current zone', async () => {
  const db = seedScopedDb(VALVE_EUI);
  db.exec("UPDATE irrigation_zones SET deleted_at = '2026-08-13T00:00:00.000Z' WHERE id = 1");
  try {
    scopeHelper._resetForTests();
    const response = await executeFunction(loadNode('scoped-device-assign-router'), {
      msg: scopedRequest(
        2,
        'res1',
        'PUT',
        '/api/irrigation-zones/2/devices/DENDRO1',
        { id: '2', deveui: 'DENDRO1' },
      ),
      env: ENV,
      db,
    });
    assert.equal(response.result[1].statusCode, 409);
    assert.equal(response.result[1].payload.current_zone_name, 'Z One');
    assert.equal(response.result[1].payload.current_zone_deleted, true);
  } finally {
    db.close();
    scopeHelper._resetForTests();
  }
});

function seedRegisterCloudUserIds(db) {
  db.exec(`
    UPDATE users
       SET cloud_user_id = CASE id
         WHEN 1 THEN 1001
         WHEN 2 THEN 2002
         WHEN 3 THEN 3003
       END;
  `);
}

test('X5: REGISTER_DEVICE refuses an EUI another account already claimed', async () => {
  const db = seedScopedDb(VALVE_EUI);
  try {
    seedRegisterCloudUserIds(db);
    const response = await applyRegister(db, 'DENDRO1', { cloudUserId: 1001, userUuid: 'u-admin' });
    const ack = response.result[0].specialAck;

    assert.equal(ack.result, 'FAILED');
    assert.equal(ack.code, 'ALREADY_CLAIMED');
    assert.equal(ack.step, 'claim');
    assert.equal(response.provisionCalls, 0, 'the claim fence must run before ChirpStack');
    assert.equal(
      db.prepare("SELECT user_id FROM devices WHERE deveui='DENDRO1'").get().user_id,
      2,
      'the original claim must survive'
    );
  } finally {
    db.close();
  }
});

test('X5: re-registering an EUI the same account already owns is idempotent', async () => {
  const db = seedScopedDb(VALVE_EUI);
  try {
    seedRegisterCloudUserIds(db);
    const response = await applyRegister(db, 'DENDRO1', { cloudUserId: 2002 });
    const ack = response.result[0].specialAck;
    assert.equal(ack.result, 'SUCCESS');
    assert.equal(ack.state, 'ALREADY_REGISTERED');
    assert.equal(ack.provisionedInChirpStack, true);
    assert.equal(response.provisionCalls, 1, 'same-owner registration must reprovision to repair missing or zero keys');
  } finally {
    db.close();
  }
});

test('N1: flag-off REGISTER_DEVICE still fences a cross-owner claim with the legacy FAILED ACK', async () => {
  const db = seedScopedDb(VALVE_EUI);
  const tracker = { provisionCalls: 0 };
  try {
    seedRegisterCloudUserIds(db);
    const response = await executeFunction(loadNode('cs-reg-cloud-fn'), {
      msg: registerCommand('DENDRO1', { cloudUserId: 1001, userUuid: 'u-admin' }),
      env: REGISTER_ENV_FLAG_OFF,
      db,
      libOverrides: { chirpstack: fakeChirpstackLib(tracker) },
    });
    const ack = response.result[0].specialAck;
    assert.equal(ack.result, 'FAILED');
    assert.equal(ack.code, 'ALREADY_CLAIMED');
    assert.equal(ack.state, 'FAILED');
    assert.equal(tracker.provisionCalls, 0, 'flag-off cross-owner claims must not reach ChirpStack');
    assert.equal(
      db.prepare("SELECT user_id FROM devices WHERE deveui='DENDRO1'").get().user_id,
      2,
      'the original owner must remain unchanged'
    );

    const ackMessage = await executeFunction(loadNode('cs-reg-cloud-ack-fn'), {
      msg: response.result[0],
      env: REGISTER_ENV_FLAG_OFF,
      db,
    });
    assert.equal(
      ackMessage.result.payload,
      '{"commandId":"cmd-DENDRO1","eventUuid":null,"aggregateType":null,"aggregateKey":"DENDRO1","result":"FAILED","state":"FAILED","commandType":"REGISTER_DEVICE","appliedSyncVersion":null,"deviceEui":"DENDRO1","provisionedInChirpStack":false,"error":"DevEUI DENDRO1 is already claimed on this gateway","step":"claim","code":"ALREADY_CLAIMED"}'
    );
  } finally {
    db.close();
  }
});

test('N1: flag-off REGISTER_DEVICE still rejects a type conflict before provisioning', async () => {
  const db = seedScopedDb(VALVE_EUI);
  const tracker = { provisionCalls: 0 };
  try {
    seedRegisterCloudUserIds(db);
    const response = await executeFunction(loadNode('cs-reg-cloud-fn'), {
      msg: registerCommand('DENDRO1', { cloudUserId: 2002, deviceType: 'KIWI_SENSOR' }),
      env: REGISTER_ENV_FLAG_OFF,
      db,
      libOverrides: { chirpstack: fakeChirpstackLib(tracker) },
    });
    const ack = response.result[0].specialAck;
    assert.equal(ack.result, 'FAILED');
    assert.equal(ack.code, 'TYPE_CONFLICT');
    assert.equal(ack.state, 'FAILED');
    assert.equal(tracker.provisionCalls, 0, 'type conflicts must be rejected before ChirpStack');
    assert.equal(
      db.prepare("SELECT type_id, user_id FROM devices WHERE deveui='DENDRO1'").get().type_id,
      'DRAGINO_LSN50'
    );
  } finally {
    db.close();
  }
});

test('N2: REGISTER_DEVICE resolves the claimant by userUuid before cloud_user_id', async () => {
  const db = seedScopedDb(VALVE_EUI);
  db.exec(`
    INSERT INTO devices (
      deveui, name, type_id, user_id, irrigation_zone_id, created_at, updated_at
    ) VALUES ('N2UUID1', 'UUID claim target', 'DRAGINO_LSN50', NULL, NULL, '2026-01-01', '2026-01-01');
  `);
  const tracker = { provisionCalls: 0 };
  try {
    const response = await executeFunction(loadNode('cs-reg-cloud-fn'), {
      msg: registerCommand('N2UUID1', { userUuid: 'u-res1', cloudUserId: 9999 }),
      env: REGISTER_ENV,
      db,
      libOverrides: { chirpstack: fakeChirpstackLib(tracker) },
    });
    const ack = response.result[0].specialAck;
    const row = db.prepare(
      "SELECT user_id, irrigation_zone_id, deleted_at FROM devices WHERE deveui='N2UUID1'"
    ).get();
    assert.equal(ack.result, 'SUCCESS');
    assert.equal(row.user_id, 2, 'the stable local user UUID must select user 2');
    assert.equal(row.irrigation_zone_id, null);
    assert.equal(row.deleted_at, null);
    assert.equal(tracker.provisionCalls, 1);
  } finally {
    db.close();
  }
});

test('N2: an unmapped principal fails without mutation or ChirpStack provisioning', async () => {
  const db = seedScopedDb(VALVE_EUI);
  db.exec(`
    INSERT INTO devices (
      deveui, name, type_id, user_id, irrigation_zone_id, created_at, updated_at
    ) VALUES ('N2UNKNOWN1', 'Unknown principal target', 'DRAGINO_LSN50', NULL, NULL, '2026-01-01', '2026-01-01');
  `);
  const tracker = { provisionCalls: 0 };
  try {
    const response = await executeFunction(loadNode('cs-reg-cloud-fn'), {
      msg: registerCommand('N2UNKNOWN1', { userUuid: 'u-not-local', cloudUserId: 9999 }),
      env: REGISTER_ENV,
      db,
      libOverrides: { chirpstack: fakeChirpstackLib(tracker) },
    });
    const ack = response.result[0].specialAck;
    const row = db.prepare(
      "SELECT user_id, irrigation_zone_id, deleted_at, sync_version FROM devices WHERE deveui='N2UNKNOWN1'"
    ).get();
    assert.equal(ack.result, 'FAILED');
    assert.equal(ack.code, 'UNKNOWN_PRINCIPAL');
    assert.equal(ack.state, 'FAILED');
    assert.equal(row.user_id, null);
    assert.equal(row.irrigation_zone_id, null);
    assert.equal(row.deleted_at, null);
    assert.equal(row.sync_version, 1);
    assert.equal(tracker.provisionCalls, 0);
  } finally {
    db.close();
  }
});

test('N2: an unmapped principal is not treated as the owner of user 1 device', async () => {
  const db = seedScopedDb(VALVE_EUI);
  const tracker = { provisionCalls: 0 };
  try {
    const response = await executeFunction(loadNode('cs-reg-cloud-fn'), {
      msg: registerCommand('DENDRO2', { userUuid: 'u-not-local', cloudUserId: 9999 }),
      env: REGISTER_ENV,
      db,
      libOverrides: { chirpstack: fakeChirpstackLib(tracker) },
    });
    const ack = response.result[0].specialAck;
    const row = db.prepare(
      "SELECT user_id, irrigation_zone_id, sync_version FROM devices WHERE deveui='DENDRO2'"
    ).get();
    assert.equal(ack.result, 'FAILED');
    assert.equal(ack.code, 'UNKNOWN_PRINCIPAL');
    assert.equal(row.user_id, 1);
    assert.equal(row.irrigation_zone_id, 2);
    assert.equal(row.sync_version, 1);
    assert.equal(tracker.provisionCalls, 0);
  } finally {
    db.close();
  }
});

test('R8: an unclaimed existing device is claimed, revived, provisioned, and assigned', async () => {
  const db = seedScopedDb(VALVE_EUI);
  db.exec(`
    INSERT INTO devices (
      deveui, name, type_id, user_id, irrigation_zone_id, sync_version,
      deleted_at, created_at, updated_at
    ) VALUES (
      'UNCLAIMED1', 'Old sensor', 'DRAGINO_LSN50', NULL, NULL, 4,
      '2026-08-01T00:00:00.000Z', '2026-01-01', '2026-08-01'
    );
  `);
  try {
    seedRegisterCloudUserIds(db);
    const response = await applyRegister(db, 'UNCLAIMED1', {
      cloudUserId: 2002,
      zoneUuid: 'z-1',
    });
    const ack = response.result[0].specialAck;
    const row = db.prepare(
      "SELECT user_id, irrigation_zone_id, deleted_at FROM devices WHERE deveui='UNCLAIMED1'"
    ).get();

    assert.equal(ack.result, 'SUCCESS');
    assert.equal(ack.provisionedInChirpStack, true);
    assert.equal(response.provisionCalls, 1);
    assert.equal(row.user_id, 2);
    assert.equal(row.irrigation_zone_id, 1);
    assert.equal(row.deleted_at, null);
  } finally {
    db.close();
  }
});

test('§10: a flag-off gateway ignores a cloud zoneUuid and keeps the legacy ACK shape', async () => {
  const db = seedScopedDb(VALVE_EUI);
  try {
    const response = await applyRegisterFlagOff(db, 'FLAGOFF1', { zoneUuid: 'z-1' });
    const ack = response.result[0].specialAck;

    assert.equal(ack.result, 'SUCCESS');
    assert.ok(
      !Object.prototype.hasOwnProperty.call(ack, 'zoneAssignedId'),
      'flag-off ACKs must not gain zoneAssignedId'
    );
    assert.ok(
      !Object.prototype.hasOwnProperty.call(ack, 'zoneWarning'),
      'flag-off ACKs must not gain zoneWarning'
    );
    assert.equal(
      db.prepare("SELECT irrigation_zone_id FROM devices WHERE deveui='FLAGOFF1'").get()
        .irrigation_zone_id,
      null,
      'a flag-off gateway must not honor a cloud-supplied zoneUuid'
    );
  } finally {
    db.close();
  }
});

test('§10: the flag-off command ACK payload carries no zone keys', async () => {
  const db = seedScopedDb(VALVE_EUI);
  try {
    const applied = await applyRegisterFlagOff(db, 'FLAGOFF2', { zoneUuid: 'z-1' });
    const ackMessage = await executeFunction(loadNode('cs-reg-cloud-ack-fn'), {
      msg: applied.result[0],
      env: REGISTER_ENV_FLAG_OFF,
      db,
    });
    const payload = JSON.parse(ackMessage.result.payload);

    assert.equal(
      ackMessage.result.payload,
      '{"commandId":"cmd-FLAGOFF2","eventUuid":null,"aggregateType":null,"aggregateKey":"FLAGOFF2","result":"SUCCESS","state":"APPLIED","commandType":"REGISTER_DEVICE","appliedSyncVersion":null,"deviceEui":"FLAGOFF2","provisionedInChirpStack":true}'
    );
    assert.equal(payload.commandType, 'REGISTER_DEVICE');
    assert.equal(payload.result, 'SUCCESS');
    assert.ok(!('zoneAssignedId' in payload), 'no zoneAssignedId on a flag-off ACK payload');
    assert.ok(!('zoneWarning' in payload), 'no zoneWarning on a flag-off ACK payload');
  } finally {
    db.close();
  }
});

test('X9: a key-verification reconciliation flag survives the REGISTER_DEVICE ACK', async () => {
  const db = seedScopedDb(VALVE_EUI);
  try {
    const response = await executeFunction(loadNode('cs-reg-cloud-ack-fn'), {
      msg: {
        specialAck: {
          commandId: 'cmd-verify-keys',
          commandType: 'REGISTER_DEVICE',
          result: 'FAILED',
          state: 'FAILED',
          verificationRequired: true,
          error: 'key read-back did not match',
        },
        payload: {},
      },
      env: REGISTER_ENV,
      db,
    });
    const payload = JSON.parse(response.result.payload);
    assert.equal(payload.verificationRequired, true);
  } finally {
    db.close();
  }
});

test('§10: flag-off REGISTER_DEVICE ACK bytes omit the scoped verificationRequired field', async () => {
  const db = seedScopedDb(VALVE_EUI);
  try {
    const response = await executeFunction(loadNode('cs-reg-cloud-ack-fn'), {
      msg: {
        specialAck: {
          commandId: 'cmd-flagoff-verify',
          commandType: 'REGISTER_DEVICE',
          result: 'FAILED',
          state: 'FAILED',
          verificationRequired: true,
          error: 'key read-back did not match',
        },
        payload: {},
      },
      env: REGISTER_ENV_FLAG_OFF,
      db,
    });
    assert.equal(
      response.result.payload,
      '{"commandId":"cmd-flagoff-verify","eventUuid":null,"aggregateType":null,"aggregateKey":null,"result":"FAILED","state":"FAILED","commandType":"REGISTER_DEVICE","appliedSyncVersion":null,"deviceEui":null,"provisionedInChirpStack":false,"error":"key read-back did not match"}'
    );
  } finally {
    db.close();
  }
});

test('X9: CS Register compensation failure produces only the explicit HTTP response', () => {
  const source = loadNode('cs-register-device-fn').func;
  assert.doesNotMatch(
    source,
    /guarded ChirpStack compensation failed:[\s\S]*?, msg\)/,
    'compensation logging must not route the request message into a second response'
  );
});

test('X12: admin flow asserts that guarded SQL replacements changed their anchors', () => {
  const source = loadNode('scoped-admin-account-router').func;
  assert.match(source, /const roleGuardedSql = scope\.buildDeroleUserGuardedSql\(\)/);
  assert.match(source, /if \(guardedSql === roleGuardedSql\)/);
  assert.match(source, /const disableGuardedSql = scope\.buildDisableUserGuardedSql\(\)/);
  assert.match(source, /if \(guardedSql === disableGuardedSql\)/);
});

test('P9: REGISTER_DEVICE resolves zoneUuid and assigns the device on registration', async () => {
  const db = seedScopedDb(VALVE_EUI);
  try {
    const response = await applyRegister(db, 'CLOUDREG1', { zoneUuid: 'z-1' });

    const ack = response.result[0].specialAck;
    assert.equal(ack.result, 'SUCCESS');
    assert.equal(ack.zoneAssignedId, 1);
    assert.equal(ack.zoneWarning, null);

    const row = db.prepare("SELECT irrigation_zone_id, sync_version FROM devices WHERE deveui='CLOUDREG1'").get();
    assert.equal(row.irrigation_zone_id, 1, 'the device must land in the resolved zone');
    assert.ok(Number(row.sync_version) >= 2, 'P11: the row-wise assignment UPDATE must bump sync_version');
  } finally {
    db.close();
  }
});

test('P9: an unknown or deleted zoneUuid registers unassigned with an ACK warning', async () => {
  const db = seedScopedDb(VALVE_EUI);
  db.prepare("UPDATE irrigation_zones SET deleted_at = '2026-01-01T00:00:00.000Z' WHERE id = 2").run();
  try {
    const unknown = await applyRegister(db, 'CLOUDREG2', { zoneUuid: 'z-does-not-exist' });
    assert.equal(unknown.result[0].specialAck.result, 'SUCCESS', 'an unknown zone must not fail the registration');
    assert.equal(unknown.result[0].specialAck.zoneAssignedId, null);
    assert.match(unknown.result[0].specialAck.zoneWarning, /z-does-not-exist/);
    assert.equal(
      db.prepare("SELECT irrigation_zone_id FROM devices WHERE deveui='CLOUDREG2'").get().irrigation_zone_id,
      null,
    );

    const deleted = await applyRegister(db, 'CLOUDREG3', { zoneUuid: 'z-2' });
    assert.equal(deleted.result[0].specialAck.result, 'SUCCESS');
    assert.equal(deleted.result[0].specialAck.zoneAssignedId, null);
    assert.match(deleted.result[0].specialAck.zoneWarning, /z-2/);
  } finally {
    db.close();
  }
});

test('P9: REGISTER_DEVICE without zoneUuid keeps registering unassigned', async () => {
  const db = seedScopedDb(VALVE_EUI);
  try {
    const response = await applyRegister(db, 'CLOUDREG4');
    assert.equal(response.result[0].specialAck.result, 'SUCCESS');
    assert.equal(response.result[0].specialAck.zoneAssignedId, null);
    assert.equal(response.result[0].specialAck.zoneWarning, null);
    assert.equal(
      db.prepare("SELECT irrigation_zone_id FROM devices WHERE deveui='CLOUDREG4'").get().irrigation_zone_id,
      null,
    );
  } finally {
    db.close();
  }
});

test('W4: a REGISTER_DEVICE replay never pulls a device out of the zone it already sits in', async () => {
  const db = seedScopedDb(VALVE_EUI);
  try {
    seedRegisterCloudUserIds(db);
    const response = await applyRegister(db, 'DENDRO1', { cloudUserId: 2002, zoneUuid: 'z-2' });
    assert.equal(response.result[0].specialAck.result, 'SUCCESS');
    assert.equal(response.provisionCalls, 1, 'same-owner replay must reach ChirpStack re-provisioning');
    assert.equal(
      db.prepare("SELECT irrigation_zone_id FROM devices WHERE deveui='DENDRO1'").get().irrigation_zone_id,
      1,
    );
  } finally {
    db.close();
  }
});

test('P9: the command ACK payload carries the zone warning to the cloud', async () => {
  const db = seedScopedDb(VALVE_EUI);
  try {
    const applied = await applyRegister(db, 'CLOUDREG5', { zoneUuid: 'z-nope' });
    const ackMessage = await executeFunction(loadNode('cs-reg-cloud-ack-fn'), {
      msg: applied.result[0],
      env: REGISTER_ENV,
      db,
    });
    const payload = JSON.parse(ackMessage.result.payload);
    assert.equal(payload.commandType, 'REGISTER_DEVICE');
    assert.equal(payload.result, 'SUCCESS');
    assert.equal(payload.zoneAssignedId, null);
    assert.match(payload.zoneWarning, /z-nope/);
  } finally {
    db.close();
  }
});

function seedUnassignedDeleteTarget(db) {
  db.exec(`
    INSERT INTO devices (
      deveui, name, type_id, user_id, irrigation_zone_id, created_at, updated_at
    ) VALUES
      ('TYPO1', 'Mistyped LSN50', 'DRAGINO_LSN50', 1, NULL, '2026-01-01', '2026-01-01');
  `);
}

test('W10: a researcher can delete an unassigned device', async () => {
  const db = seedScopedDb(VALVE_EUI);
  seedUnassignedDeleteTarget(db);
  try {
    const response = await executeFunction(loadNode('scoped-device-delete-router'), {
      msg: scopedRequest(2, 'res1', 'DELETE', '/api/devices/TYPO1', { deveui: 'TYPO1' }),
      env: ENV,
      db,
    });
    assert.equal(response.result[1].statusCode, 200);

    // The route unclaims; it must NOT hard-delete and must NOT tombstone.
    const row = db.prepare("SELECT user_id, irrigation_zone_id, deleted_at, sync_version FROM devices WHERE deveui='TYPO1'").get();
    assert.ok(row, 'the row must survive as an unclaimed device, not be hard-deleted');
    assert.equal(row.user_id, null);
    assert.equal(row.irrigation_zone_id, null);
    assert.equal(row.deleted_at, null, 'this route unclaims; it does not tombstone');
    assert.ok(Number(row.sync_version) >= 2, 'P11: the row-wise unclaim UPDATE must bump sync_version');
  } finally {
    db.close();
    scopeHelper._resetForTests();
  }
});

test('W10: a deleted device leaves the account-wide device list', async () => {
  // The point of the pairing: the row SURVIVES in the table (delete unclaims,
  // it does not tombstone) but must LEAVE the list every account now shares.
  // Without Task 1's d.user_id IS NOT NULL lifecycle filter, delete would be a
  // visual no-op in scoped mode.
  const db = seedScopedDb(VALVE_EUI);
  seedUnassignedDeleteTarget(db);
  try {
    const before = await executeFunction(loadNode('get-devices-query'), {
      msg: { payload: [{ id: 1 }], authUserId: 1 },
      env: ENV,
      db,
    });
    assert.ok(
      db.prepare(before.result[0].topic).all().some((row) => row.deveui === 'TYPO1'),
      'test setup: an admin must see the device before it is deleted'
    );

    scopeHelper._resetForTests();
    const deleted = await executeFunction(loadNode('scoped-device-delete-router'), {
      msg: scopedRequest(2, 'res1', 'DELETE', '/api/devices/TYPO1', { deveui: 'TYPO1' }),
      env: ENV,
      db,
    });
    assert.equal(deleted.result[1].statusCode, 200);

    scopeHelper._resetForTests();
    const after = await executeFunction(loadNode('get-devices-query'), {
      msg: { payload: [{ id: 1 }], authUserId: 1 },
      env: ENV,
      db,
    });
    assert.ok(
      !db.prepare(after.result[0].topic).all().some((row) => row.deveui === 'TYPO1'),
      'a researcher deleting the device must remove it from the admin list too'
    );
    assert.ok(
      db.prepare("SELECT deveui FROM devices WHERE deveui='TYPO1'").get(),
      'and the row must still exist: this is an unclaim, not a hard delete'
    );
  } finally {
    db.close();
    scopeHelper._resetForTests();
  }
});

test('W10: a viewer still cannot delete an unassigned device', async () => {
  const db = seedScopedDb(VALVE_EUI);
  seedUnassignedDeleteTarget(db);
  try {
    const response = await executeFunction(loadNode('scoped-device-delete-router'), {
      msg: scopedRequest(3, 'view1', 'DELETE', '/api/devices/TYPO1', { deveui: 'TYPO1' }),
      env: ENV,
      db,
    });
    assert.equal(response.result[1].statusCode, 403);
    assert.equal(
      db.prepare("SELECT user_id FROM devices WHERE deveui='TYPO1'").get().user_id,
      1,
      'a denied delete must not unclaim the device'
    );
  } finally {
    db.close();
    scopeHelper._resetForTests();
  }
});

test('W10: the zone-assigned delete gate is unchanged', async () => {
  const db = seedScopedDb(VALVE_EUI);
  try {
    // admin1 has no write scope on zone 1, where DENDRO1 lives.
    const foreign = await executeFunction(loadNode('scoped-device-delete-router'), {
      msg: scopedRequest(1, 'admin1', 'DELETE', '/api/devices/DENDRO1', { deveui: 'DENDRO1' }),
      env: ENV,
      db,
    });
    assert.equal(foreign.result[1].statusCode, 404);
    assert.equal(
      db.prepare("SELECT irrigation_zone_id FROM devices WHERE deveui='DENDRO1'").get().irrigation_zone_id,
      1
    );

    scopeHelper._resetForTests();
    const missing = await executeFunction(loadNode('scoped-device-delete-router'), {
      msg: scopedRequest(2, 'res1', 'DELETE', '/api/devices/NOPE', { deveui: 'NOPE' }),
      env: ENV,
      db,
    });
    assert.equal(missing.result[1].statusCode, 404);

    scopeHelper._resetForTests();
    const inScope = await executeFunction(loadNode('scoped-device-delete-router'), {
      msg: scopedRequest(2, 'res1', 'DELETE', '/api/devices/DENDRO1', { deveui: 'DENDRO1' }),
      env: ENV,
      db,
    });
    assert.equal(inScope.result[1].statusCode, 200, 'an in-scope zone-assigned delete still works');
  } finally {
    db.close();
    scopeHelper._resetForTests();
  }
});

// PR-N (Fable consult Q5/Q7, consult-consolidated.md): POST /api/system/reboot
// ('Reboot'), POST /api/system/fan ('Fan Control') and PUT /api/system/settings
// verified a bearer token but never a role, so under scope any authenticated
// viewer could reboot the gateway or drive the fan -- main's own W1 rule is
// "ownership+role-gated writes". Mirrors the 4 Admin Read Guards' use of
// scope.authorizeAdminRead, via assertAuthenticatedRole(db, auth, 'admin', ...)
// instead since these are bearer-verified inline (no shared admin-read guard
// node to reuse). Flag-gated exactly like the #201 hermetic rule: the new
// block only calls osiLib.require('scope') when OSI_SCOPED_ACCESS is on, so a
// lost/corrupt osi-scope-helper file cannot 500 either route when the flag is
// off (verify-auth-flag-off-hermetic.js covers this).

const noopCp = { exec: () => {} };
// No simulated fan hardware: findFanControl() must fail closed to "not
// available" (503) rather than touch this real host's /sys/class/hwmon or
// /sys/class/pwm -- this workstation is not a gateway and must never have its
// real fan hardware driven by a test.
const fakeFsNoFanHardware = {
  readdirSync: () => { const e = new Error('ENOENT (hermetic test stub)'); e.code = 'ENOENT'; throw e; },
  accessSync: () => { const e = new Error('ENOENT (hermetic test stub)'); e.code = 'ENOENT'; throw e; },
};

// Simulates the raw-PWM branch (no hwmon, a pwmchip2 channel that is already
// exported) with the PWM period read and the pre-period-write disable both
// failing, to exercise the two empty catches Codex flagged in the raw-PWM
// setup path (PR #244 flows.json:4582) without touching real hardware.
const fakeFsRawPwmReadFailures = {
  readdirSync: () => { const e = new Error('ENOENT (no hwmon, hermetic test stub)'); e.code = 'ENOENT'; throw e; },
  accessSync: () => {}, // pwmchip2 detected, and the pwm3 channel is already exported
  readFileSync: (p) => {
    if (String(p).endsWith('/period')) throw new Error('EIO period read (hermetic test stub)');
    throw new Error('unexpected readFileSync path in fakeFsRawPwmReadFailures: ' + p);
  },
  writeFileSync: (p, value) => {
    if (String(p).endsWith('/enable') && value === '0') {
      throw new Error('EIO disable write (hermetic test stub)');
    }
    // period/duty_cycle/enable=1 writes succeed silently.
  },
};

function systemWriteRequest(userId, username, body = {}) {
  return {
    req: {
      headers: { authorization: makeAuthHeader({ userId, username, secret: AUTH_SECRET }) },
      body,
    },
    payload: body,
  };
}

test('PR-N: Reboot rejects a viewer with 403 under scope', async () => {
  scopeHelper._resetForTests();
  const db = seedScopedDb(VALVE_EUI);
  try {
    const response = await executeFunction(loadNode('sys-reboot-fn'), {
      msg: systemWriteRequest(3, 'view1'),
      env: ENV,
      db,
      globals: { cp: noopCp },
    });
    assert.equal(response.result.statusCode, 403);
    assert.equal(response.result.payload.error, 'Forbidden');
  } finally {
    db.close();
  }
});

test('PR-N: Reboot allows an admin under scope', async () => {
  scopeHelper._resetForTests();
  const db = seedScopedDb(VALVE_EUI);
  try {
    const response = await executeFunction(loadNode('sys-reboot-fn'), {
      msg: systemWriteRequest(1, 'admin1'),
      env: ENV,
      db,
      globals: { cp: noopCp },
    });
    assert.equal(response.result.statusCode, 200);
    assert.equal(response.result.payload.status, 'rebooting');
  } finally {
    db.close();
  }
});

test('PR-N: Reboot flag-off preserves the legacy bearer-only behavior for a viewer', async () => {
  scopeHelper._resetForTests();
  const db = seedScopedDb(VALVE_EUI);
  try {
    const response = await executeFunction(loadNode('sys-reboot-fn'), {
      msg: systemWriteRequest(3, 'view1'),
      env: { ...ENV, OSI_SCOPED_ACCESS: '0' },
      db,
      globals: { cp: noopCp },
    });
    assert.equal(response.result.statusCode, 200, 'flag-off must not role-gate the legacy route');
  } finally {
    db.close();
  }
});

test('PR-N: Fan Control rejects a viewer with 403 under scope', async () => {
  scopeHelper._resetForTests();
  const db = seedScopedDb(VALVE_EUI);
  try {
    const response = await executeFunction(loadNode('sys-fan-fn'), {
      msg: systemWriteRequest(3, 'view1', { speed: 100 }),
      env: ENV,
      db,
      globals: { fs: fakeFsNoFanHardware },
    });
    assert.equal(response.result.statusCode, 403);
    assert.equal(response.result.payload.error, 'Forbidden');
  } finally {
    db.close();
  }
});

test('PR-N: Fan Control allows an admin past the role gate under scope', async () => {
  scopeHelper._resetForTests();
  const db = seedScopedDb(VALVE_EUI);
  try {
    const response = await executeFunction(loadNode('sys-fan-fn'), {
      msg: systemWriteRequest(1, 'admin1', { speed: 100 }),
      env: ENV,
      db,
      globals: { fs: fakeFsNoFanHardware },
    });
    // This test env simulates no fan hardware, so the node's own
    // hardware-availability check returns 503 after the role gate --
    // asserting "not 403" proves the admin passed the role gate itself.
    assert.notEqual(response.result.statusCode, 403);
    assert.equal(response.result.statusCode, 503);
    // findFanControl()'s hwmon/pwmchip2 catches must surface the underlying
    // read/access failure via node.warn instead of swallowing it silently
    // (Codex P1, PR #244 flows.json:4582) -- fakeFsNoFanHardware throws on
    // both readdirSync and accessSync, so both catches must fire here.
    assert.ok(
      response.warnings.some((w) => w.includes('Fan Control: hwmon enumeration failed')),
      'hwmon enumeration failure must be logged, not swallowed'
    );
    assert.ok(
      response.warnings.some((w) => w.includes('Fan Control: pwmchip2 access check failed')),
      'pwmchip2 access failure must be logged, not swallowed'
    );
  } finally {
    db.close();
  }
});

test('Fan Control: raw-PWM setup catches surface period-read/disable failures via node.warn', async () => {
  scopeHelper._resetForTests();
  const db = seedScopedDb(VALVE_EUI);
  try {
    const response = await executeFunction(loadNode('sys-fan-fn'), {
      msg: systemWriteRequest(1, 'admin1', { speed: 100 }),
      env: ENV,
      db,
      globals: { fs: fakeFsRawPwmReadFailures },
    });
    // Both failures are recovered from (curPeriod defaults to 0, the period
    // write proceeds unconditionally), so the request still completes --
    // the point of this test is that the two previously-empty catches now
    // log instead of swallowing.
    assert.equal(response.result.statusCode, 200);
    assert.ok(
      response.warnings.some((w) => w.includes('Fan Control: PWM period read failed')),
      'PWM period read failure must be logged, not swallowed'
    );
    assert.ok(
      response.warnings.some((w) => w.includes('Fan Control: PWM disable before period write failed')),
      'PWM disable-before-period-write failure must be logged, not swallowed'
    );
  } finally {
    db.close();
  }
});

test('PR-N: Fan Control flag-off preserves the legacy bearer-only behavior for a viewer', async () => {
  scopeHelper._resetForTests();
  const db = seedScopedDb(VALVE_EUI);
  try {
    const response = await executeFunction(loadNode('sys-fan-fn'), {
      msg: systemWriteRequest(3, 'view1', { speed: 100 }),
      env: { ...ENV, OSI_SCOPED_ACCESS: '0' },
      db,
      globals: { fs: fakeFsNoFanHardware },
    });
    assert.notEqual(response.result.statusCode, 403, 'flag-off must not role-gate the legacy route');
  } finally {
    db.close();
  }
});

// #400: filing an improvement request needs an enabled account in scoped mode.
// Any enabled role may file one (the request belongs to the caller); a disabled
// account is refused before the diagnostics are read or the row is written.
const IMPROVEMENT_REQUEST_BODY = {
  type: 'bug',
  severity: 'idea',
  area: 'other',
  title: 'Scoped filing',
  description: 'A description that is long enough',
  consent_public: true,
  consent_diagnostics: true,
};

function improvementRequestCounts(db) {
  return {
    requests: db.prepare('SELECT COUNT(*) AS n FROM improvement_requests').get().n,
    queued: db.prepare(
      "SELECT COUNT(*) AS n FROM sync_outbox WHERE aggregate_type = 'WORK_REQUEST'"
    ).get().n,
  };
}

async function postImprovementRequest(db, userId, username, env = ENV, libOverrides = {}) {
  scopeHelper._resetForTests();
  return executeFunction(loadNode('improvement-requests-api-router'), {
    msg: scopedRequest(
      userId,
      username,
      'POST',
      '/api/improvement-requests',
      {},
      { ...IMPROVEMENT_REQUEST_BODY }
    ),
    env,
    db,
    libOverrides,
  });
}

test('#400: a disabled account cannot file an improvement request and nothing is queued', async () => {
  const db = seedScopedDb(VALVE_EUI);
  try {
    db.prepare("UPDATE users SET disabled_at = '2026-07-01' WHERE id = 2").run();
    // Record every statement, so the test also pins that the refusal comes
    // before the diagnostics read (the device counts).
    const statements = [];
    const recording = new Proxy(db, {
      get(target, key) {
        if (key === 'prepare') return (sql) => { statements.push(sql); return target.prepare(sql); };
        const value = target[key];
        return typeof value === 'function' ? value.bind(target) : value;
      },
    });
    const response = await postImprovementRequest(recording, 2, 'res1');
    assert.equal(response.result.statusCode, 403);
    assert.equal(response.result.payload.request_id, undefined);
    assert.deepEqual(improvementRequestCounts(db), { requests: 0, queued: 0 });
    assert.ok(statements.length > 0, 'the recording database saw the decision');
    assert.equal(statements.some((sql) => /FROM devices/.test(sql)), false, 'no diagnostics read');
  } finally {
    db.close();
  }
});

test('#400: an enabled account of any role still files an improvement request', async () => {
  const db = seedScopedDb(VALVE_EUI);
  try {
    const researcher = await postImprovementRequest(db, 2, 'res1');
    assert.equal(researcher.result.statusCode, 201);
    assert.equal(researcher.result.payload.local_status, 'QUEUED');
    const viewer = await postImprovementRequest(db, 3, 'view1');
    assert.equal(viewer.result.statusCode, 201);
    assert.deepEqual(improvementRequestCounts(db), { requests: 2, queued: 2 });
    assert.deepEqual(
      db.prepare('SELECT user_id FROM improvement_requests ORDER BY user_id').all().map((row) => row.user_id),
      [2, 3]
    );
  } finally {
    db.close();
  }
});

test('#400: flag-off filing is unchanged and never loads the scope helper', async () => {
  const db = seedScopedDb(VALVE_EUI);
  try {
    db.prepare("UPDATE users SET disabled_at = '2026-07-01' WHERE id = 2").run();
    const loaded = [];
    const response = await postImprovementRequest(
      db,
      2,
      'res1',
      { ...ENV, OSI_SCOPED_ACCESS: '0' },
      {
        osiLib: {
          require(name) {
            loaded.push(name);
            return { ok: false, error: 'flag-off must not load modules' };
          },
        },
      }
    );
    assert.equal(response.result.statusCode, 201);
    assert.deepEqual(loaded, []);
    assert.deepEqual(improvementRequestCounts(db), { requests: 1, queued: 1 });
  } finally {
    db.close();
  }
});

// #404: setting a weather station's zones changes only assignments to zones in
// the caller's scope. An assignment to a zone outside it stays as it is, and so
// does what the outbox tells the cloud; a request that names such a zone is
// refused as before. Scope here is what the helper grants: owned plus granted
// zones, for an admin too.
function seedSharedStation() {
  const db = seedScopedDb(VALVE_EUI);
  db.exec(`
    UPDATE user_zone_assignments SET deleted_at = '2026-07-01' WHERE assignment_uuid = 'g-3';
    UPDATE devices SET gateway_device_eui = '00000000000000A1' WHERE deveui = 'WX1';
    INSERT INTO sync_link_state (peer_node, linked, updated_at) VALUES ('cloud', 1, '2026-01-01');
    INSERT INTO weather_station_zones (deveui, zone_id) VALUES ('WX1', 1), ('WX1', 2);
    INSERT INTO weather_station_zone_state (deveui, sync_version, updated_at) VALUES ('WX1', 1, '2026-01-01');
  `);
  return db;
}

function stationZones(db) {
  return db.prepare(
    "SELECT zone_id FROM weather_station_zones WHERE deveui = 'WX1' ORDER BY zone_id"
  ).all().map((row) => row.zone_id);
}

function stationZoneEvents(db) {
  return db.prepare(
    "SELECT payload_json FROM sync_outbox WHERE op = 'WEATHER_STATION_ZONES_REPLACED' ORDER BY rowid"
  ).all().map((row) => JSON.parse(row.payload_json).zone_uuids);
}

async function setStationZones(db, userId, username, zoneIds, env = ENV) {
  scopeHelper._resetForTests();
  return executeFunction(loadNode('scoped-weather-zone-assign-router'), {
    msg: scopedRequest(
      userId,
      username,
      'PUT',
      '/api/devices/WX1/zone-assignments',
      { deveui: 'WX1' },
      { zone_ids: zoneIds }
    ),
    env,
    db,
  });
}

test('#404: a scoped caller never changes a station assignment outside its zones', async () => {
  const db = seedSharedStation();
  try {
    const keep = await setStationZones(db, 2, 'res1', [1]);
    assert.equal(keep.result[1].statusCode, 200);
    assert.deepEqual(keep.result[1].payload.zone_ids, [1, 2]);
    assert.deepEqual(stationZones(db), [1, 2]);

    const clear = await setStationZones(db, 2, 'res1', []);
    assert.equal(clear.result[1].statusCode, 200);
    assert.deepEqual(clear.result[1].payload.zone_ids, [2]);
    assert.deepEqual(stationZones(db), [2], 'only the in-scope assignment is removed');

    const events = stationZoneEvents(db);
    assert.deepEqual(events, [['z-1', 'z-2'], ['z-2']], 'no event tells the cloud zone 2 lost the station');

    // A zone outside the caller's scope that the station is not assigned to
    // may not be added: 404, nothing changes, nothing is queued. A second
    // station already on that zone does not count as this station having it.
    db.exec(`
      INSERT INTO irrigation_zones (id, name, user_id, zone_uuid, timezone, scheduling_mode)
      VALUES (4, 'Z Four', 1, 'z-4', 'UTC', 'local');
      INSERT INTO devices (deveui, name, type_id, user_id, created_at, updated_at)
      VALUES ('WX2', 'Weather 2', 'SENSECAP_S2120', 1, '2026-01-01', '2026-01-01');
      INSERT INTO weather_station_zones (deveui, zone_id) VALUES ('WX2', 4);
    `);
    for (const named of [[4], [1, 4], [2, 4]]) {
      const refused = await setStationZones(db, 2, 'res1', named);
      assert.equal(refused.result[1].statusCode, 404, `adding zone 4 is refused: ${named}`);
      assert.deepEqual(refused.result[1].payload, { error: 'Zone not found' });
    }
    assert.deepEqual(stationZones(db), [2]);
    assert.deepEqual(
      db.prepare("SELECT zone_id FROM weather_station_zones WHERE deveui = 'WX2'").all().map((row) => row.zone_id),
      [4]
    );
    assert.equal(stationZoneEvents(db).length, events.length, 'a refused request queues nothing');

    // A caller left with no zone at all removes nothing.
    db.exec(`
      UPDATE irrigation_zones SET user_id = 1 WHERE id = 1;
      UPDATE user_zone_assignments SET deleted_at = '2026-07-01' WHERE assignment_uuid = 'g-1';
      INSERT INTO weather_station_zones (deveui, zone_id) VALUES ('WX1', 1);
    `);
    const noZones = await setStationZones(db, 2, 'res1', []);
    assert.equal(noZones.result[1].statusCode, 200);
    assert.deepEqual(stationZones(db), [1, 2]);
  } finally {
    db.close();
  }
});

test('#404: the full current list from the zone picker saves for a partial-scope caller', async () => {
  // The GUI picker starts from every zone the station has (device.zone_ids)
  // and sends the whole set back. A zone outside the caller's scope that is
  // already assigned may be named and is left as it is.
  const db = seedSharedStation();
  try {
    db.exec(`
      INSERT INTO irrigation_zones (id, name, user_id, zone_uuid, timezone, scheduling_mode)
      VALUES (3, 'Z Three', 2, 'z-3', 'UTC', 'local');
    `);
    for (const [request, expected] of [
      [[1, 2], [1, 2]],
      [[1, 2, 3], [1, 2, 3]],
      [[2, 3], [2, 3]],
      [[2], [2]],
    ]) {
      const response = await setStationZones(db, 2, 'res1', request);
      assert.equal(response.result[1].statusCode, 200, `request ${request}`);
      assert.deepEqual(response.result[1].payload.zone_ids, expected);
      assert.deepEqual(stationZones(db), expected);
    }
    assert.ok(
      stationZoneEvents(db).every((zoneUuids) => zoneUuids.includes('z-2')),
      'no event drops the out-of-scope assignment'
    );
  } finally {
    db.close();
  }
});

test('#404: an assignment to a deleted outside-scope zone is preserved', async () => {
  const db = seedSharedStation();
  try {
    db.exec("UPDATE irrigation_zones SET deleted_at = '2026-07-01' WHERE id = 2");
    const response = await setStationZones(db, 2, 'res1', [1, 2]);
    assert.equal(response.result[1].statusCode, 200);
    assert.deepEqual(stationZones(db), [1, 2]);
    // The outbox's canonical zone list omits deleted zones independently of
    // the preserved local assignment.
    assert.deepEqual(stationZoneEvents(db), [['z-1']]);
  } finally {
    db.close();
  }
});

test('#404: an admin holding both zones still sets the full list', async () => {
  const db = seedSharedStation();
  try {
    db.exec(`
      INSERT INTO user_zone_assignments (assignment_uuid, user_uuid, zone_uuid, created_at)
      VALUES ('g-4', 'u-admin', 'z-1', '2026-01-01');
      DELETE FROM weather_station_zones;
    `);
    const full = await setStationZones(db, 1, 'admin1', [1, 2]);
    assert.equal(full.result[1].statusCode, 200);
    assert.deepEqual(stationZones(db), [1, 2]);
    const one = await setStationZones(db, 1, 'admin1', [2]);
    assert.equal(one.result[1].statusCode, 200);
    assert.deepEqual(stationZones(db), [2]);
    const none = await setStationZones(db, 1, 'admin1', []);
    assert.equal(none.result[1].statusCode, 200);
    assert.deepEqual(stationZones(db), []);
    assert.deepEqual(stationZoneEvents(db), [['z-1', 'z-2'], ['z-2'], []]);
  } finally {
    db.close();
  }
});

test('#404: flag-off the scoped router passes the request on untouched', async () => {
  const db = seedSharedStation();
  try {
    const response = await setStationZones(db, 2, 'res1', [], { ...ENV, OSI_SCOPED_ACCESS: '0' });
    assert.ok(response.result[0], 'the request goes on to the legacy handler');
    assert.equal(response.result[1], null);
    assert.deepEqual(response.result[0].payload, { zone_ids: [] });
    assert.deepEqual(stationZones(db), [1, 2]);
    assert.deepEqual(stationZoneEvents(db), []);
  } finally {
    db.close();
  }
});

// Gateway-wide writes: linking or unlinking the cloud account, a forced sync
// and a history rollup run. With scoped access on, each entry goes through an
// admin guard before its handler; with the flag off the guard passes every
// request on untouched, so the handler's own bearer check is the whole rule,
// as before.
const ADMIN_SYSTEM_WRITES = [
  {
    label: 'account link',
    entry: 'al-link-in',
    guard: 'account-link-admin-write-guard',
    handler: 'al-link-validate',
    response: 'al-link-resp',
    method: 'POST',
    path: '/api/account-link',
  },
  {
    label: 'account unlink',
    entry: 'al-unlink-in',
    guard: 'account-unlink-admin-write-guard',
    handler: 'al-unlink-func',
    response: 'al-unlink-resp',
    method: 'DELETE',
    path: '/api/account-link',
  },
  {
    label: 'force sync',
    entry: 'sync-force-http',
    guard: 'sync-force-admin-write-guard',
    handler: 'sync-force-build',
    response: 'sync-force-response',
    method: 'POST',
    path: '/api/sync/force',
  },
  {
    label: 'history rollup run',
    entry: 'history-rollups-run-http',
    guard: 'history-rollups-admin-write-guard',
    handler: 'history-rollup-tick-fn',
    response: 'history-api-response',
    method: 'POST',
    path: '/api/history/rollups/run',
  },
];

function adminSystemWriteRequest(route, authorization) {
  const headers = authorization ? { authorization } : {};
  return {
    req: { method: route.method, path: route.path, url: route.path, headers, params: {}, query: {}, body: {} },
    payload: {},
  };
}

// osiLib for the flag-off runs: any helper load fails the test, because the
// flag-off path must not touch the scope helper or the database.
const OSI_LIB_UNTOUCHED = {
  require(name) {
    throw new Error('osiLib.require(' + JSON.stringify(name) + ') reached with scoped access off');
  },
};

async function runAdminSystemGuard(route, authorization, options = {}) {
  scopeHelper._resetForTests();
  const db = seedScopedDb(VALVE_EUI);
  try {
    if (options.mutateDb) options.mutateDb(db);
    const msg = adminSystemWriteRequest(route, authorization);
    const out = await executeFunction(loadNode(route.guard), {
      msg,
      env: options.env || ENV,
      db,
      libOverrides: options.libOverrides || {},
    });
    assert.ok(Array.isArray(out.result) && out.result.length === 2,
      route.guard + ' answers on exactly two outputs');
    return { pass: out.result[0], refuse: out.result[1], sent: msg, errors: out.errors };
  } finally {
    db.close();
  }
}

const bearerFor = (userId, username) => makeAuthHeader({ userId, username, secret: AUTH_SECRET });

test('admin system writes: each entry goes through its admin guard to the unchanged handler', () => {
  for (const route of ADMIN_SYSTEM_WRITES) {
    const entry = loadNode(route.entry);
    assert.equal(entry.type, 'http in');
    assert.equal(entry.method, route.method.toLowerCase());
    assert.equal(entry.url, route.path);
    assert.deepEqual(entry.wires, [[route.guard]], route.label + ': the entry is wired only to its guard');
    const guard = loadNode(route.guard);
    assert.equal(guard.type, 'function');
    assert.equal(guard.z, entry.z, route.label + ': the guard sits on the entry\'s tab');
    assert.equal(guard.outputs, 2);
    assert.deepEqual(guard.wires, [[route.handler], [route.response]]);
  }
  // Internal callers keep their direct path: the cloud's force-sync command
  // and the rollup timer carry no user and never pass the HTTP guard.
  assert.ok(loadNode('cs-reg-cloud-fn').wires.flat().includes('sync-force-build'));
  assert.ok(loadNode('history-rollups-schedule').wires.flat().includes('history-rollup-tick-fn'));
});

test('admin system writes: scoped, a researcher, a viewer and a disabled admin are refused with 403', async () => {
  for (const route of ADMIN_SYSTEM_WRITES) {
    for (const [userId, username, mutateDb] of [
      [2, 'res1'],
      [3, 'view1'],
      [1, 'admin1', (db) => db.prepare("UPDATE users SET disabled_at = '2026-07-01' WHERE id = 1").run()],
    ]) {
      const run = await runAdminSystemGuard(route, bearerFor(userId, username), { mutateDb });
      const who = route.label + ' as ' + username + (mutateDb ? ' (disabled)' : '');
      assert.equal(run.pass, null, who + ': the handler must not run');
      assert.equal(run.refuse && run.refuse.statusCode, 403, who);
      assert.equal(run.refuse.payload.message, 'Forbidden', who);
    }
  }
});

test('admin system writes: scoped, a missing, forged or stale token is refused with 401', async () => {
  for (const route of ADMIN_SYSTEM_WRITES) {
    for (const [label, authorization] of [
      ['no token', null],
      ['forged token', makeAuthHeader({ userId: 1, username: 'admin1', secret: 'another-secret' })],
      ['token of a removed account', bearerFor(9, 'gone')],
    ]) {
      const run = await runAdminSystemGuard(route, authorization);
      assert.equal(run.pass, null, route.label + ' with ' + label + ': the handler must not run');
      assert.equal(run.refuse && run.refuse.statusCode, 401, route.label + ' with ' + label);
    }
  }
});

test('admin system writes: scoped, an enabled admin passes on to the handler unchanged', async () => {
  for (const route of ADMIN_SYSTEM_WRITES) {
    const authorization = bearerFor(1, 'admin1');
    const run = await runAdminSystemGuard(route, authorization);
    assert.equal(run.refuse, null, route.label);
    assert.equal(run.pass, run.sent, route.label + ': the same message goes on');
    assert.equal(run.pass.statusCode, undefined, route.label);
    assert.equal(run.pass.req.headers.authorization, authorization, route.label);
    assert.deepEqual(run.errors, [], route.label);
  }
});

test('admin system writes: flag off, every request passes on untouched without loading a helper', async () => {
  const envOff = { ...ENV, OSI_SCOPED_ACCESS: '0' };
  for (const route of ADMIN_SYSTEM_WRITES) {
    for (const [label, authorization] of [
      ['researcher', bearerFor(2, 'res1')],
      ['viewer', bearerFor(3, 'view1')],
      ['no token', null],
    ]) {
      const run = await runAdminSystemGuard(route, authorization, {
        env: envOff,
        libOverrides: { osiLib: OSI_LIB_UNTOUCHED },
      });
      assert.equal(run.refuse, null, route.label + ' (' + label + ')');
      assert.equal(run.pass, run.sent, route.label + ' (' + label + '): the same message goes on');
      assert.equal(run.pass.statusCode, undefined, route.label + ' (' + label + ')');
      assert.deepEqual(run.errors, [], route.label + ' (' + label + ')');
    }
  }
});

const path434 = require('node:path');
const profileNames434 = ['bcm2712', 'bcm2709'];
const gateway434 = 'A840410000000042';
const card434 = gateway434 + ':gateway:hub';
const adminRoutes434 = [
  { id: 'account-link-admin-write-guard', method: 'POST', path: '/api/account-link' },
  { id: 'account-unlink-admin-write-guard', method: 'DELETE', path: '/api/account-link' },
  { id: 'sync-force-admin-write-guard', method: 'POST', path: '/api/sync/force' },
  { id: 'get-gateway-location-auth-fn', method: 'GET',
    path: `/api/gateways/${gateway434}/location`, params: { gatewayEui: gateway434 } },
  { id: 'history-rollups-admin-write-guard', method: 'POST', path: '/api/history/rollups/run' },
  { id: 'database-download-admin-read-guard', method: 'GET', path: '/download/database' },
  { id: 'sync-state-admin-read-guard', method: 'GET', path: '/api/sync/state' },
  { id: 'system-stats-admin-read-guard', method: 'GET', path: '/api/system/stats' },
  { id: 'fieldtest-download-admin-read-guard', method: 'GET', path: '/download-fieldtest' },
  { id: 'sync-outbox-recover-admin-guard', method: 'POST', path: '/api/sync/outbox/recover' },
];
const diagnosticsGlobals434 = {
  fs: {
    existsSync: () => false,
    readFileSync(filePath) {
      if (String(filePath).includes('/thermal/')) return '42000\n';
      if (String(filePath).endsWith('/period')) return '100\n';
      if (String(filePath).endsWith('/duty_cycle')) return '50\n';
      return '';
    },
    readdirSync: () => [],
    accessSync() { const error = new Error('not found'); error.code = 'ENOENT'; throw error; },
  },
  os: {
    loadavg: () => [0.1, 0.2, 0.3],
    totalmem: () => 1024 * 1024 * 1024,
    freemem: () => 512 * 1024 * 1024,
    cpus: () => [{}, {}],
  },
};

function profile434(name) {
  const root = path434.resolve(__dirname, '..');
  return {
    name,
    flowPath: path434.join(root, `conf/full_raspberrypi_bcm27xx_${name}/files/usr/share/flows.json`),
    scope: require(path434.join(root,
      `conf/full_raspberrypi_bcm27xx_${name}/files/usr/share/node-red/osi-scope-helper`)),
  };
}

function req434(id, username, method, routePath, params = {}, body = {}) {
  return scopedRequest(id, username, method, routePath, params, body);
}

async function run434(profile, nodeId, db, msg, extra = {}) {
  return executeFunction(loadNode(nodeId, profile.flowPath), {
    msg, db,
    env: { ...ENV, DEVICE_EUI: '0016C001F1000001' },
    osiLibModules: { scope: profile.scope },
    ...extra,
  });
}

async function warm434(profile, db, uuid = 'u-admin') {
  return profile.scope.resolveScope(facadeDb(db), uuid, { scopedMode: true });
}

test('R1 all ten scoped admin guards reject warm-cache demotion and disablement',
  { concurrency: false }, async () => {
    for (const name of profileNames434) for (const route of adminRoutes434) {
      const profile = profile434(name);
      profile.scope._resetForTests();
      const db = seedScopedDb();
      try {
        const allowedMsg = req434(1, 'admin1', route.method, route.path, route.params || {});
        const allowed = await run434(profile, route.id, db, allowedMsg);
        assert.strictEqual(allowed.result[0], allowedMsg, `${name}/${route.id}: valid admin reaches handler`);
        assert.equal(allowed.result[1], null, `${name}/${route.id}: valid admin has no refusal`);
        assert.equal(allowed.result[0].statusCode, undefined, `${name}/${route.id}: guard did not answer route`);
        if (route.id === 'sync-outbox-recover-admin-guard') {
          assert.equal(allowed.result[0]._recoveryActor, 'admin1');
        }
      } finally { db.close(); profile.scope._resetForTests(); }
    }
    for (const name of profileNames434) for (const route of adminRoutes434) for (const change of [
      "UPDATE users SET role='viewer' WHERE id=1",
      "UPDATE users SET disabled_at='2026-10-26' WHERE id=1",
    ]) {
      const profile = profile434(name);
      profile.scope._resetForTests();
      const db = seedScopedDb();
      try {
        await warm434(profile, db);
        db.exec(change);
        const out = await run434(profile, route.id, db,
          req434(1, 'admin1', route.method, route.path, route.params || {}));
        assert.equal(out.result[0], null, `${name}/${route.id}: no success output`);
        assert.equal(out.result[1].statusCode, 403, `${name}/${route.id}: denied output`);
        assert.equal(out.result[1]._recoveryActor, undefined);
      } finally { db.close(); profile.scope._resetForTests(); }
    }
  });

test('R2 reboot scheduling and fan writes occur only after a fresh admin decision',
  { concurrency: false }, async () => {
    const realTimer = global.setTimeout;
    const scheduled = [];
    const execs = [];
    const fanWrites = [];
    const fakeCp = { exec: (command) => { execs.push(command); } };
    const fakeFanFs = { ...fakeFsRawPwmReadFailures,
      writeFileSync(name, value) {
        fanWrites.push([name, value]);
        return fakeFsRawPwmReadFailures.writeFileSync(name, value);
      },
    };
    global.setTimeout = (fn, ms) => { scheduled.push({ fn, ms }); return scheduled.length; };
    try {
      for (const name of profileNames434) for (const kind of ['demoted', 'disabled', 'db-fault']) {
        const profile = profile434(name);
        profile.scope._resetForTests();
        const db = seedScopedDb();
        try {
          await warm434(profile, db);
          if (kind === 'demoted') db.exec("UPDATE users SET role='viewer' WHERE id=1");
          if (kind === 'disabled') db.exec("UPDATE users SET disabled_at='2026-10-26' WHERE id=1");
          const faultDb = { get: async () => { throw new Error('fixture-db-fault'); },
            close: (cb) => cb() };
          const overrides = kind === 'db-fault'
            ? { osiDb: { Database: function Database() { return faultDb; } } } : {};
          const timerBefore = scheduled.length;
          const execBefore = execs.length;
          const writeBefore = fanWrites.length;
          const reboot = await run434(profile, 'sys-reboot-fn', db,
            req434(1, 'admin1', 'POST', '/api/system/reboot'),
            { globals: { cp: fakeCp, fs: fakeFanFs }, libOverrides: overrides });
          assert.equal(reboot.result.statusCode, kind === 'db-fault' ? 500 : 403);
          assert.equal(scheduled.length, timerBefore, `${name}/${kind}: no reboot timer`);
          assert.equal(execs.length, execBefore, `${name}/${kind}: no reboot execution`);
          const fan = await run434(profile, 'sys-fan-fn', db,
            req434(1, 'admin1', 'POST', '/api/system/fan', {}, { speed: 100 }),
            { globals: { cp: fakeCp, fs: fakeFanFs }, libOverrides: overrides });
          assert.equal(fan.result.statusCode, kind === 'db-fault' ? 500 : 403);
          assert.equal(fanWrites.length, writeBefore, `${name}/${kind}: no fan write`);
        } finally { db.close(); profile.scope._resetForTests(); }
      }
      for (const name of profileNames434) {
        const profile = profile434(name);
        profile.scope._resetForTests();
        const db = seedScopedDb();
        try {
          const before = scheduled.length;
          const out = await run434(profile, 'sys-reboot-fn', db,
            req434(1, 'admin1', 'POST', '/api/system/reboot'),
            { globals: { cp: fakeCp, fs: fakeFanFs } });
          assert.equal(out.result.statusCode, 200);
          assert.equal(scheduled.length, before + 1);
          assert.equal(scheduled[before].ms, 3000);
          const execBefore = execs.length;
          scheduled[before].fn();
          assert.deepEqual(execs.slice(execBefore), ['reboot']);
          const fan = await run434(profile, 'sys-fan-fn', db,
            req434(1, 'admin1', 'POST', '/api/system/fan', {}, { speed: 100 }),
            { globals: { cp: fakeCp, fs: fakeFanFs } });
          assert.equal(fan.result.statusCode, 200);
          assert.ok(fanWrites.length > 0);
        } finally { db.close(); profile.scope._resetForTests(); }
      }
    } finally { global.setTimeout = realTimer; }
  });

test('R3 account status and improvement admin GETs reject stale role; viewer filing remains',
  { concurrency: false }, async () => {
    for (const name of profileNames434) {
      const profile = profile434(name);
      profile.scope._resetForTests();
      const db = seedScopedDb();
      try {
        const allowedStatus = await run434(profile, 'al-status-decode', db,
          req434(1, 'admin1', 'GET', '/api/account-link/status'));
        assert.ok(allowedStatus.result[0], `${name}: valid status GET reaches its query`);
        assert.equal(allowedStatus.result[1], null);
        assert.ok(Array.isArray(allowedStatus.result[0].payload));
        for (const routePath of ['/api/improvement-requests',
          '/api/improvement-requests/diagnostics-preview']) {
          const allowedRead = await run434(profile, 'improvement-requests-api-router', db,
            req434(1, 'admin1', 'GET', routePath), { globals: diagnosticsGlobals434 });
          assert.equal(allowedRead.result.statusCode, 200,
            `${name}/${routePath}: valid admin GET reaches response`);
        }
      } finally { db.close(); profile.scope._resetForTests(); }
    }
    for (const name of profileNames434) for (const change of [
      "UPDATE users SET role='viewer' WHERE id=1",
      "UPDATE users SET disabled_at='2026-10-26' WHERE id=1",
    ]) {
      const profile = profile434(name);
      profile.scope._resetForTests();
      const db = seedScopedDb();
      try {
        await warm434(profile, db);
        db.exec(change);
        const status = await run434(profile, 'al-status-decode', db,
          req434(1, 'admin1', 'GET', '/api/account-link/status'));
        assert.equal(status.result[0], null);
        assert.equal(status.result[1].statusCode, 403);
        for (const routePath of ['/api/improvement-requests',
          '/api/improvement-requests/diagnostics-preview']) {
          const read = await run434(profile, 'improvement-requests-api-router', db,
            req434(1, 'admin1', 'GET', routePath), { globals: diagnosticsGlobals434 });
          assert.equal(read.result.statusCode, 403);
          assert.equal(read.result.payload.generated_at, undefined);
          assert.ok(!Array.isArray(read.result.payload));
        }
      } finally { db.close(); profile.scope._resetForTests(); }
    }
    for (const name of profileNames434) {
      const profile = profile434(name);
      profile.scope._resetForTests();
      const db = seedScopedDb();
      const body = { type: 'bug', severity: 'annoying', area: 'system',
        title: 'Visible issue', description: 'A reproducible fixture issue.',
        consent_public: true, consent_diagnostics: false };
      try {
        const before = db.prepare('SELECT COUNT(*) AS n FROM improvement_requests').get().n;
        const filed = await run434(profile, 'improvement-requests-api-router', db,
          req434(3, 'view1', 'POST', '/api/improvement-requests', {}, body));
        assert.equal(filed.result.statusCode, 201);
        assert.equal(db.prepare('SELECT COUNT(*) AS n FROM improvement_requests').get().n, before + 1);
        db.exec("UPDATE users SET disabled_at='2026-10-26' WHERE id=3");
        profile.scope.invalidateScope('u-view1');
        const denied = await run434(profile, 'improvement-requests-api-router', db,
          req434(3, 'view1', 'POST', '/api/improvement-requests', {}, body));
        assert.equal(denied.result.statusCode, 403);
        assert.equal(db.prepare('SELECT COUNT(*) AS n FROM improvement_requests').get().n, before + 1);
      } finally { db.close(); profile.scope._resetForTests(); }
    }
  });

test('R4 gateway history GET PUT POST reject demoted admin before context or preference writes',
  { concurrency: false }, async () => {
    const cases = [
      ['GET', `/api/history/gateways/${gateway434}/cards`, { gatewayEui: gateway434 }, {}],
      ['PUT', `/api/history/gateways/${gateway434}/cards/${card434}/preferences`,
        { gatewayEui: gateway434, cardId: card434 }, { pinned: true, manualOrder: 2 }],
      ['POST', `/api/history/gateways/${gateway434}/cards/${card434}/opened`,
        { gatewayEui: gateway434, cardId: card434 }, {}],
    ];
    for (const name of profileNames434) for (const [method, routePath, params, body] of cases) {
      const profile = profile434(name);
      profile.scope._resetForTests();
      const db = seedScopedDb();
      db.prepare('UPDATE irrigation_zones SET gateway_device_eui=? WHERE id=2').run(gateway434);
      try {
        db.prepare(`INSERT INTO history_card_preferences
          (user_id,owner_user_uuid,scope_type,gateway_eui,card_id,pinned,manual_order,open_count,updated_at)
          VALUES (1,'u-admin','gateway',?,?,0,1,0,'2026-01-01')`)
          .run(gateway434, card434);
        const beforeCount = db.prepare('SELECT COUNT(*) AS n FROM history_card_preferences').get().n;
        const allowed = await run434(profile, 'history-api-router-fn', db,
          req434(1, 'admin1', method, routePath, params, body));
        assert.equal(allowed.result.statusCode, 200, `${name}/${method}: valid card route succeeds`);
        const preference = db.prepare(`SELECT pinned,manual_order,open_count,last_opened_at
          FROM history_card_preferences WHERE user_id=1 AND gateway_eui=? AND card_id=?`)
          .get(gateway434, card434);
        assert.equal(db.prepare('SELECT COUNT(*) AS n FROM history_card_preferences').get().n,
          beforeCount, `${name}/${method}: existing preference reused`);
        if (method === 'PUT') {
          assert.deepEqual({ pinned: preference.pinned, manual_order: preference.manual_order,
            open_count: preference.open_count },
          { pinned: 1, manual_order: 2, open_count: 0 });
        } else if (method === 'POST') {
          assert.equal(preference.open_count, 1);
          assert.ok(preference.last_opened_at, `${name}: opened timestamp recorded`);
        } else {
          assert.equal(preference.pinned, 0);
          assert.equal(preference.open_count, 0);
        }
      } finally { db.close(); profile.scope._resetForTests(); }
    }
    for (const name of profileNames434) for (const [method, routePath, params, body] of cases)
    for (const change of ["UPDATE users SET role='viewer' WHERE id=1",
      "UPDATE users SET disabled_at='2026-10-26' WHERE id=1"]) {
      const profile = profile434(name);
      profile.scope._resetForTests();
      const db = seedScopedDb();
      db.exec(`UPDATE irrigation_zones SET gateway_device_eui='${gateway434}' WHERE id=2`);
      try {
        const current = await run434(profile, 'history-api-router-fn', db,
          req434(1, 'admin1', 'GET', `/api/history/gateways/${gateway434}/cards`,
            { gatewayEui: gateway434 }));
        assert.equal(current.result.statusCode, 200, `${name}: valid gateway context`);
        db.prepare(`INSERT OR REPLACE INTO history_card_preferences
          (user_id,owner_user_uuid,scope_type,gateway_eui,card_id,pinned,manual_order,open_count,updated_at)
          VALUES (1,'u-admin','gateway',?,?,0,1,0,'2026-01-01')`)
          .run(gateway434, card434);
        const preferenceSql = `SELECT pinned,manual_order,open_count,updated_at
          FROM history_card_preferences WHERE user_id=1 AND gateway_eui=? AND card_id=?`;
        const before = db.prepare(preferenceSql).get(gateway434, card434);
        const beforeCount = db.prepare('SELECT COUNT(*) AS n FROM history_card_preferences').get().n;
        profile.scope._resetForTests();
        await warm434(profile, db);
        db.exec(change);
        const baseFacade = facadeDb(db);
        const gatewayReads = [];
        const watched = { ...baseFacade,
          get(sql, params, cb) {
            if (String(sql).includes('gateway_device_eui')) gatewayReads.push(sql);
            return baseFacade.get(sql, params, cb);
          },
          all(sql, params, cb) {
            if (String(sql).includes('gateway_device_eui')) gatewayReads.push(sql);
            return baseFacade.all(sql, params, cb);
          } };
        const out = await run434(profile, 'history-api-router-fn', db,
          req434(1, 'admin1', method, routePath, params, body),
          { libOverrides: { osiDb: { Database: function Database() { return watched; } } } });
        assert.equal(out.result.statusCode, 403, `${name}/${method}: fresh admin role`);
        assert.equal(gatewayReads.length, 0, `${name}/${method}: no gateway context read`);
        assert.deepEqual(db.prepare(preferenceSql).get(gateway434, card434), before,
          `${name}/${method}: existing preference unchanged`);
        assert.equal(db.prepare('SELECT COUNT(*) AS n FROM history_card_preferences').get().n,
          beforeCount, `${name}/${method}: no preference insert`);
      } finally { db.close(); profile.scope._resetForTests(); }
    }
    for (const name of profileNames434) {
      const profile = profile434(name);
      profile.scope._resetForTests();
      const db = seedScopedDb();
      try {
        const zone = await run434(profile, 'history-api-router-fn', db,
          req434(2, 'res1', 'GET', '/api/history/zones/2/cards', { zoneId: '2' }));
        assert.equal(zone.result.statusCode, 200, `${name}: zone history remains account-wide`);
        db.exec(`CREATE TABLE IF NOT EXISTS history_workspaces (
          id INTEGER PRIMARY KEY AUTOINCREMENT,
          user_id INTEGER NOT NULL, owner_user_uuid TEXT, zone_id INTEGER,
          name TEXT NOT NULL, workspace_json TEXT NOT NULL,
          is_default INTEGER NOT NULL DEFAULT 0,
          created_at TEXT NOT NULL, updated_at TEXT NOT NULL
        );
        INSERT INTO history_workspaces(user_id,owner_user_uuid,zone_id,name,workspace_json,created_at,updated_at)
        VALUES(1,'u-admin',2,'Foreign','{}','2026-01-01','2026-01-01');`);
        const foreign = await run434(profile, 'history-api-router-fn', db,
          req434(2, 'res1', 'PUT', '/api/history/workspaces/1', { id: '1' },
            { name: 'Changed' }));
        assert.equal(foreign.result.statusCode, 404);
        assert.equal(db.prepare('SELECT name FROM history_workspaces WHERE id=1').get().name, 'Foreign');
      } finally { db.close(); profile.scope._resetForTests(); }
    }
  });

test('R5 supported local and cloud mutations invalidate target or all pending loads',
  { concurrency: false }, async () => {
    for (const name of profileNames434) {
      const profile = profile434(name);
      profile.scope._resetForTests();
      const db = seedScopedDb();
      try {
        const created = await run434(profile, 'scoped-admin-account-router', db,
          req434(1, 'admin1', 'POST', '/api/users', {},
            { username: 'second-admin', password: 'temporary-pass', role: 'admin' }));
        assert.equal(created.result.statusCode, 201);
        const uuid = created.result.payload.user_uuid;
        for (const [routePath, body, expectedRole, disabled] of [
          [`/api/users/${uuid}/role`, { role: 'viewer' }, 'viewer', false],
          [`/api/users/${uuid}/disabled`, { disabled: true }, 'viewer', true],
          [`/api/users/${uuid}/role`, { role: 'admin' }, 'admin', true],
          [`/api/users/${uuid}/disabled`, { disabled: false }, 'admin', false],
        ]) {
          const warm = await warm434(profile, db, uuid);
          const out = await run434(profile, 'scoped-admin-account-router', db,
            req434(1, 'admin1', 'PUT', routePath, { uuid }, body));
          assert.equal(out.result.statusCode, 200);
          const row = db.prepare('SELECT role,disabled_at FROM users WHERE user_uuid=?').get(uuid);
          assert.equal(row.role, expectedRole);
          assert.equal(Boolean(row.disabled_at), disabled);
          const after = await warm434(profile, db, uuid);
          assert.notStrictEqual(after, warm, 'supported mutation invalidates cached object');
          assert.equal(after.role, expectedRole);
          assert.equal(after.disabled, disabled);
        }
      } finally { db.close(); profile.scope._resetForTests(); }

      const commandDb = seedScopedDb();
      const userUuid = 'aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa';
      const gateway = '0016C001F1000001';
      const commandId = 'bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb';
      commandDb.prepare("INSERT INTO users(username,password_hash,created_at,user_uuid,role,sync_version) VALUES('field-user','h','2026-01-01',?,'admin',1)").run(userUuid);
      const commandFacade = facadeDb(commandDb);
      const entered = (() => { let resolve; const promise = new Promise((done) => { resolve = done; }); return { promise, resolve }; })();
      const release = (() => { let resolve; const promise = new Promise((done) => { resolve = done; }); return { promise, resolve }; })();
      const loadingDb = { ...commandFacade,
        async get(sql, params) {
          const row = await commandFacade.get(sql, params);
          if (sql.includes('WHERE user_uuid = ?') && params[0] === userUuid) {
            entered.resolve(); await release.promise;
          }
          return row;
        } };
      const envelope = {
        commandId: 434, commandType: 'UPSERT_SCOPED_USER',
        payload: { command_id: commandId, command_type: 'UPSERT_SCOPED_USER',
          effect_key: `scoped_user:${userUuid}:1`,
          user: { user_uuid: userUuid, gateway_device_eui: gateway,
            username: 'field-user', role: 'viewer', disabled_at: null,
            base_sync_version: 1, password_hash: null } },
      };
      let invalidations = 0;
      const trackedScope = { invalidateScope() {
        invalidations += 1; profile.scope.invalidateScope();
      } };
      try {
        const waiting = profile.scope.resolveScope(loadingDb, userUuid, { scopedMode: true });
        await entered.promise;
        const commands = require(path434.resolve(__dirname, '..',
          `conf/full_raspberrypi_bcm27xx_${name}/files/usr/share/node-red/osi-scoped-access-commands`));
        const applied = await commands.applyScopedAccessCommand(commandFacade, envelope,
          { gateway_device_eui: gateway, scope_helper: trackedScope });
        assert.equal(applied.ack.result, 'APPLIED');
        assert.equal(invalidations, 1);
        assert.equal(commandDb.prepare('SELECT role FROM users WHERE user_uuid=?').get(userUuid).role, 'viewer');
        release.resolve();
        assert.equal((await waiting).role, 'viewer');
        assert.equal((await profile.scope.resolveScope(commandFacade, userUuid, { scopedMode: true })).role, 'viewer');
        const conflict = await commands.applyScopedAccessCommand(commandFacade,
          { ...envelope, commandId: 435, payload: { ...envelope.payload,
            command_id: 'cccccccc-cccc-4ccc-8ccc-cccccccccccc' } },
          { gateway_device_eui: gateway, scope_helper: trackedScope });
        assert.equal(conflict.ack.result, 'CONFLICT');
        assert.equal(invalidations, 1);
        assert.equal(commandDb.prepare('SELECT role FROM users WHERE user_uuid=?').get(userUuid).role, 'viewer');
        const replay = await commands.applyScopedAccessCommand(commandFacade, envelope,
          { gateway_device_eui: gateway, scope_helper: trackedScope });
        assert.equal(replay.ack.result, 'APPLIED');
        assert.equal(invalidations, 2, 'stored APPLIED replay retains shipped invalidation');
      } finally {
        release.resolve(); commandDb.close(); profile.scope._resetForTests();
        require(path434.resolve(__dirname, '..',
          `conf/full_raspberrypi_bcm27xx_${name}/files/usr/share/node-red/osi-scoped-access-commands`))._resetForTests();
      }
    }
  });

test('R6 flag-off guards and full-scope wildcard keep their old bearer boundary',
  { concurrency: false }, async () => {
    const oldFlag = process.env.OSI_SCOPED_ACCESS;
    const realTimer = global.setTimeout;
    const scheduled = [];
    process.env.OSI_SCOPED_ACCESS = '';
    global.setTimeout = (fn, ms) => { scheduled.push({ fn, ms }); return scheduled.length; };
    try {
    for (const name of profileNames434) {
      const profile = profile434(name);
      profile.scope._resetForTests();
      const db = seedScopedDb();
      const forbiddenLib = { require() { throw new Error('flag-off scope helper touched'); } };
      try {
        for (const route of adminRoutes434) {
          const out = await run434(profile, route.id, db,
            req434(3, 'view1', route.method, route.path, route.params || {}),
            { env: { AUTH_TOKEN_SECRET: AUTH_SECRET, OSI_SCOPED_ACCESS: '0' },
              libOverrides: { osiLib: forbiddenLib } });
          assert.notEqual(out.result[0], null, `${name}/${route.id}: flag-off pass`);
          assert.equal(out.result[1], null);
        }
        const wildcardDb = { get() { throw new Error('flag-off read'); },
          all() { throw new Error('flag-off read'); } };
        const wildcard = await profile.scope.resolveScope(wildcardDb, 'u-view1', { scopedMode: false });
        assert.equal(wildcard.wildcard, true);
        const forbiddenGlobals = { cp: { exec() { throw new Error('reboot callback ran'); } },
          fs: fakeFsNoFanHardware };
        const reboot = await run434(profile, 'sys-reboot-fn', db,
          req434(3, 'view1', 'POST', '/api/system/reboot'),
          { env: { AUTH_TOKEN_SECRET: AUTH_SECRET, OSI_SCOPED_ACCESS: '0' },
            globals: forbiddenGlobals, libOverrides: { osiLib: forbiddenLib } });
        assert.equal(reboot.result.statusCode, 200);
        assert.equal(scheduled.at(-1).ms, 3000);
        // The fan work itself (osi-health-helper) is the one module a flag-off
        // Fan Control may load; the scope helper stays forbidden.
        const healthHelper = require(path434.join(path434.dirname(profile.flowPath), 'node-red', 'osi-health-helper'));
        const healthOnlyLib = { require(name) {
          if (name !== 'health-helper') throw new Error('flag-off scope helper touched');
          return { ok: true, value: healthHelper };
        } };
        const fan = await run434(profile, 'sys-fan-fn', db,
          req434(3, 'view1', 'POST', '/api/system/fan', {}, { speed: 100 }),
          { env: { AUTH_TOKEN_SECRET: AUTH_SECRET, OSI_SCOPED_ACCESS: '0' },
            globals: forbiddenGlobals, libOverrides: { osiLib: healthOnlyLib } });
        assert.equal(fan.result.statusCode, 503, 'no simulated fan hardware after bearer passes');
        for (const id of ['system-stats-admin-read-guard', 'fieldtest-download-admin-read-guard']) {
          const route = adminRoutes434.find((candidate) => candidate.id === id);
          const msg = req434(3, 'view1', route.method, route.path, route.params || {});
          msg.req.headers.authorization = 'Bearer invalid';
          const refused = await run434(profile, id, db, msg,
            { env: { AUTH_TOKEN_SECRET: AUTH_SECRET, OSI_SCOPED_ACCESS: '0' },
              libOverrides: { osiLib: forbiddenLib } });
          assert.equal(refused.result[0], null);
          assert.equal(refused.result[1].statusCode, 401);
        }
        for (const id of ['sys-reboot-fn', 'sys-fan-fn']) {
          const bad = req434(3, 'view1', 'POST', '/api/system/reboot', {}, { speed: 100 });
          bad.req.headers.authorization = 'Bearer invalid';
          const refused = await run434(profile, id, db, bad,
            { env: { AUTH_TOKEN_SECRET: AUTH_SECRET, OSI_SCOPED_ACCESS: '0' },
              globals: forbiddenGlobals, libOverrides: { osiLib: forbiddenLib } });
          assert.equal(refused.result.statusCode, 401);
        }
      } finally { db.close(); profile.scope._resetForTests(); }
    }
    } finally {
      global.setTimeout = realTimer;
      if (oldFlag === undefined) delete process.env.OSI_SCOPED_ACCESS;
      else process.env.OSI_SCOPED_ACCESS = oldFlag;
    }
  });
