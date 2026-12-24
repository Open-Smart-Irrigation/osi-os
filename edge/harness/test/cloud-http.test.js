'use strict';
const test = require('node:test'), assert = require('node:assert'), http = require('node:http');
const crypto = require('node:crypto'), fs = require('node:fs'), net = require('node:net'), path = require('node:path'), { spawnSync } = require('node:child_process');
const cloudHttp = require('../lib/cloud-http');
const { compare } = require('../lib/compare');
const { check } = require('../check-moved-farm');
const { makeExpander, expandDeep } = require('../lib/run');

const EUI = '0016C001F1000001';
const PENDING = `/api/v1/sync/gateways/${EUI}/pending-commands?limit=50`;
const EMPTY_POLL = { route: 'pending', status: 200, body: { protocol: '2', commands: [] } };
const ACKED = { route: 'acks', status: 200, body: { processed: 1, succeeded: 1, results: [{ commandId: 1, status: 'ACKED', error: null, terminal: true, leasedAgain: false }] } };

function send(port, method, target, { body, headers, timeout } = {}) {
  return new Promise((resolve, reject) => {
    const req = http.request({ host: '127.0.0.1', port, method, path: target, headers, agent: false }, (res) => {
      const chunks = [];
      res.on('data', (c) => chunks.push(c));
      res.on('end', () => resolve({ status: res.statusCode, type: res.headers['content-type'], text: Buffer.concat(chunks).toString() }));
    });
    if (timeout) req.setTimeout(timeout, () => req.destroy(new Error('client timeout')));
    req.on('error', reject);
    req.end(body);
  });
}

// Runs fn against a stand-in and resolves to the problems of the whole run.
async function problemsOf(fn) {
  const s = await cloudHttp.start();
  try { await fn(s); } catch (error) { await s.stop(); throw error; }
  return s.stop();
}
const ACKS = `/api/v1/sync/gateways/${EUI}/command-acks`;
// A client that sends exactly these bytes and then closes its connection.
const sendRaw = (port, text) => new Promise((resolve, reject) => {
  const c = net.connect(port, '127.0.0.1', () => c.write(text, () => setTimeout(() => c.destroy(), 20)));
  c.once('error', reject); c.once('close', resolve);
});

test('answers in script order and captures method, path, headers and body', async () => {
  assert.deepStrictEqual(await problemsOf(async (s) => {
    s.arm('s1', [EMPTY_POLL, ACKED]);
    const first = await send(s.port, 'GET', PENDING, { headers: { Authorization: 'Bearer t', 'X-OSI-Sync-Protocol': '2', 'User-Agent': 'x' } });
    assert.deepStrictEqual([first.status, first.type, JSON.parse(first.text)], [200, 'application/json', EMPTY_POLL.body]);
    await send(s.port, 'POST', ACKS, { body: '{"acks":[]}', headers: { 'Content-Type': 'application/json' } });
    await s.drain();
    assert.deepStrictEqual(s.take(), [
      { method: 'GET', path: PENDING, headers: { authorization: 'Bearer t', 'x-osi-sync-protocol': '2' } },
      { method: 'POST', path: ACKS, headers: { 'content-type': 'application/json' }, body: { acks: [] } }]);
  }), []);
});

test('an empty body, JSON null, a JSON string and plain text are four different bodies', async () => {
  const seen = [];
  await problemsOf(async (s) => {
    s.arm('s1', [ACKED, ACKED, ACKED, ACKED]);
    for (const body of ['', 'null', '"x"', 'x']) await send(s.port, 'POST', ACKS, { body });
    await s.drain();
    seen.push(...s.take().map(({ body, rawBody }) => ({ body, rawBody })));
  });
  assert.deepStrictEqual(seen, [{ body: undefined, rawBody: undefined }, { body: null, rawBody: undefined }, { body: 'x', rawBody: undefined }, { body: undefined, rawBody: 'x' }]);
  const step = (request) => ({ steps: [{ id: 's', kind: 'timer', db: {}, cloudHttp: [{ method: 'POST', path: ACKS, headers: {}, ...request }] }] });
  assert.strictEqual(compare(step({}), step({ body: null })).pass, false);
  assert.strictEqual(compare(step({ body: 'x' }), step({ rawBody: 'x' })).pass, false);
});

test('an unscripted request, a wrong route and an unused answer are problems', async () => {
  assert.deepStrictEqual(await problemsOf(async (s) => {
    s.arm('s1');
    assert.strictEqual((await send(s.port, 'GET', PENDING)).status, 501);
    s.take();
    s.arm('s2', [ACKED]);
    await send(s.port, 'GET', PENDING);
    await s.drain(50);
    s.take();
  }), [`s1: unscripted request GET ${PENDING}`, `s2: unscripted request GET ${PENDING}, expected acks`, 's2: scripted answer not requested: acks']);
});

test('a request between two steps survives the next arm()', async () => {
  assert.deepStrictEqual(await problemsOf(async (s) => {
    s.arm('s1'); s.take();
    await send(s.port, 'GET', PENDING);
    s.arm('s2'); s.take();
  }), [`after s1: unscripted request GET ${PENDING}`]);
});

test('a request the backend sends while it shuts down is reported by stop()', async () => {
  let late;
  assert.deepStrictEqual(await problemsOf(async (s) => {
    s.arm('s1'); s.take();
    // Sent, not awaited: the answer may never arrive.
    late = send(s.port, 'GET', PENDING).catch(() => {});
  }), [`after s1: unscripted request GET ${PENDING}`]);
  await late;
});

test('a request whose body or header never ends is recorded and is a problem', async () => {
  const problems = await problemsOf(async (s) => {
    s.arm('s1', [ACKED]);
    await sendRaw(s.port, `POST ${ACKS} HTTP/1.1\r\nHost: x\r\nContent-Length: 50\r\n\r\n{"acks"`);
    await s.drain();
    assert.deepStrictEqual(s.take(), [{ method: 'POST', path: ACKS, headers: {} }]);
    await sendRaw(s.port, `POST ${ACKS} HTTP/1.1\r\nHost: x\r\nContent-Length: 50\r\n\r\n{"acks"`);
    await sendRaw(s.port, 'GET /api/v1/sy');
  });
  assert.deepStrictEqual(problems.slice(0, 3), [`s1: request body never ended: POST ${ACKS}`, `after s1: unscripted request POST ${ACKS}`, `after s1: request body never ended: POST ${ACKS}`]);
  assert.match(problems[3], /^after s1: unreadable request: HPE_/);
  assert.strictEqual(problems.length, 4);
});

test('drop resets after the whole request arrived; hang ends at the client timeout; delay still answers', async () => {
  assert.deepStrictEqual(await problemsOf(async (s) => {
    s.arm('s1', [{ route: 'acks', drop: true }, { route: 'acks', hang: true }, { ...ACKED, delayMs: 60 }]);
    await assert.rejects(send(s.port, 'POST', ACKS, { body: '{"acks":[1]}' }), { code: 'ECONNRESET' });
    await assert.rejects(send(s.port, 'POST', ACKS, { body: '{"acks":[2]}', timeout: 80 }), /client timeout/);
    const t = Date.now();
    assert.strictEqual((await send(s.port, 'POST', ACKS, { body: '{"acks":[3]}' })).status, 200);
    assert.ok(Date.now() - t >= 55);
    await s.drain();
    assert.deepStrictEqual(s.take().map((r) => r.body.acks[0]), [1, 2, 3]);
  }), []);
});

const at = (minutes) => new Date(Date.UTC(2026, 10, 23) + minutes * 60000).toISOString();
const COMMAND = { commandId: 1, eventUuid: 'u', commandType: 'OPEN_FOR_DURATION', aggregateType: null, aggregateKey: null, appliedSyncVersion: null, actorUserUuid: null,
  payload: { commandType: 'OPEN_FOR_DURATION', expires_at: at(5) }, effectKey: 'e', expiresAt: at(5), createdAt: at(0), leaseGrantedAt: at(4), leaseExpiresAt: at(9), leasedToGateway: EUI, status: 'LEASED' };
const EVENT = { eventUuid: 'e', status: 'APPLIED', retryable: false, reason: null, resourceType: 'ZONE', resourceId: 'z', appliedSyncVersion: 1, rejectionCode: null, rejectionClass: null };
const pending = (edit) => ({ route: 'pending', status: 200, body: { protocol: '2', commands: [{ ...COMMAND, ...edit }] } });
const events = (edit, route = 'events', caps = ['conditional_irrigation_v1']) =>
  ({ route, status: 200, body: { results: [{ ...EVENT, ...edit }], supportedSyncCapabilities: caps } });
const acks = (result, counts) => ({ route: 'acks', status: 200, body: { ...ACKED.body, ...counts, results: [{ ...ACKED.body.results[0], ...result }] } });
const NONE = { resourceType: null, resourceId: null, appliedSyncVersion: null };

test('refuses answers osi-server cannot give', () => {
  const bare = { results: [{ ...EVENT }] };
  const good = [EMPTY_POLL, ACKED, { route: 'pending', status: 403 }, { route: 'acks', status: 503 }, pending(), events(), events({}, 'conditional'),
    events({ ...NONE, status: 'RETRYABLE_ERROR', retryable: true, reason: 'x' }), events({ ...NONE, status: 'REJECTED', reason: 'stale_sync_version', rejectionCode: 'stale_sync_version', rejectionClass: 'PERMANENT' }),
    acks({ status: 'STALE', error: 'x', terminal: false }, { succeeded: 0 }), { route: 'conditional', status: 503, body: { error: 'CONDITIONAL_IRRIGATION_UNSUPPORTED' } },
    { route: 'conditional', status: 503, body: { error: 'CONDITIONAL_IRRIGATION_UNSUPPORTED' }, hypothetical: 'simulated capability-off' },
    { route: 'conditional', status: 429, body: { error: 'Too many requests. Please try again later.' } },
    { ...events({}, 'events', []), hypothetical: 'simulated capability-off' },
    { route: 'events', status: 200, body: bare, hypothetical: 'pre-#525 44d39fd2' }, { route: 'conditional', status: 200, body: bare, hypothetical: '200 withdrawal test' }, { ...ACKED, delayMs: 0 }, { ...ACKED, delayMs: 60000 },
    { route: 'acks', status: 400, body: { type: 'about:blank', title: 'Bad Request', status: 400, detail: 'Malformed JSON request', instance: '/x' } }];
  const { reason, ...short } = EVENT;
  const bad = {
    'no answer': null, 'unknown route': { route: 'other', status: 200 }, 'inherited route': { route: 'toString', status: 200, body: {} }, 'unknown key': { ...EMPTY_POLL, wait: 5 },
    'pending body': { route: 'pending', status: 200, body: [] }, '403 body': { route: 'pending', status: 403, body: { error: 'x' } }, 'rate limit on pending': { route: 'pending', status: 429, body: { error: 'Too many requests. Please try again later.' } },
    'granted after expiry': pending({ leaseGrantedAt: at(6), leaseExpiresAt: at(11) }), 'one hour lease': pending({ leaseExpiresAt: at(64) }), 'granted before created': pending({ leaseGrantedAt: at(-1), leaseExpiresAt: at(4) }),
    'one hour to live': pending({ expiresAt: at(60), payload: { commandType: 'OPEN_FOR_DURATION', expires_at: at(60) } }), 'not leased': pending({ status: 'PENDING' }), 'other commandType': pending({ commandType: 'CLOSE' }),
    'field missing': { route: 'events', status: 200, body: { results: [short], supportedSyncCapabilities: ['conditional_irrigation_v1'] } }, 'unknown event status': events({ status: 'OK' }), 'retryable flag': events({ retryable: true }), 'rejection without code': events({ ...NONE, status: 'REJECTED', reason: 'x' }),
    'wrong rejection class': events({ ...NONE, status: 'REJECTED', reason: 'x', rejectionCode: 'parent_missing', rejectionClass: 'PERMANENT' }), 'conditional 503 on events': { route: 'events', status: 503, body: { error: 'CONDITIONAL_IRRIGATION_UNSUPPORTED' } },
    'events missing capabilities unmarked': { route: 'events', status: 200, body: bare }, 'events empty capabilities unmarked': events({}, 'events', []),
    'events unknown capability': events({}, 'events', ['other']), 'conditional empty capabilities': events({}, 'conditional', []),
    'conditional empty capabilities hypothetical': { ...events({}, 'conditional', []), hypothetical: 'x' },
    'hypothetical elsewhere': { ...EMPTY_POLL, hypothetical: 'x' }, 'hypothetical with singleton capabilities': { ...events(), hypothetical: 'x' },
    'hypothetical 403': { route: 'conditional', status: 403, hypothetical: 'x' }, 'hypothetical true': { route: 'events', status: 200, body: bare, hypothetical: true },
    'hypothetical an object': { route: 'events', status: 200, body: bare, hypothetical: {} }, 'hypothetical blank': { route: 'events', status: 200, body: bare, hypothetical: ' ' },
    'status toString': { route: 'events', status: 'toString', body: {} }, 'status "429"': { route: 'events', status: '429', body: { error: 'Too many requests. Please try again later.' } },
    'status "200"': { ...EMPTY_POLL, status: '200' }, 'status missing': { route: 'events', body: events().body }, 'status 200.5': { ...EMPTY_POLL, status: 200.5 },
    'delay true': { ...ACKED, delayMs: true }, 'delay a string': { ...ACKED, delayMs: '5' }, 'delay negative': { ...ACKED, delayMs: -1 }, 'delay fraction': { ...ACKED, delayMs: 1.5 }, 'delay too long': { ...ACKED, delayMs: 60001 }, 'delay null': { ...ACKED, delayMs: null },
    'extra key': { route: 'acks', status: 200, body: { ...ACKED.body, extra: 1 } }, 'unknown ack status': acks({ status: 'OK' }), 'ack flags': acks({ terminal: false }), 'ack counts': acks({}, { succeeded: 0 }),
    '500 body': { route: 'acks', status: 500, body: { title: 'x' } }, '500 without body': { route: 'acks', status: 500 }, 'drop with status': { route: 'acks', drop: true, status: 200 },
  };
  for (const a of good) cloudHttp.checkAnswer(a);
  for (const [name, a] of Object.entries(bad)) assert.throws(() => cloudHttp.checkAnswer(a), /cloudHttp/, name);
});

test('a guarded events answer matches osi-server 059232c7 capability rules', async () => {
  const refusal = { route: 'conditional', status: 503, body: { error: 'CONDITIONAL_IRRIGATION_UNSUPPORTED' } }, accepted = events({}, 'conditional');
  const markedRefusal = { ...refusal, hypothetical: 'simulated capability-off' };
  const markedWithdrawal = { route: 'conditional', status: 200, body: { results: [{ ...EVENT }] }, hypothetical: '200 withdrawal test' };
  const rateLimit = { route: 'conditional', status: 429, body: { error: 'Too many requests. Please try again later.' } };
  const tooLarge = { route: 'conditional', status: 400, body: { error: 'batch_too_large', maxEvents: 100, receivedEvents: 101 } };
  const outcome = async (answer, body) => (await problemsOf(async (s) => {
    s.arm('s1', [answer]);
    await send(s.port, 'POST', '/api/v1/sync/edge/events/conditional-irrigation-v1', { body: JSON.stringify(body) });
    await s.drain(); s.take();
  })).join();
  const listed = { events: [], capabilities: ['conditional_irrigation_v1'] };
  assert.strictEqual(await outcome(accepted, { events: [] }), '');
  assert.strictEqual(await outcome(accepted, { events: [], capabilities: null }), '');
  assert.strictEqual(await outcome(accepted, listed), '');
  assert.strictEqual(await outcome(markedWithdrawal, { events: [] }), '');
  assert.strictEqual(await outcome(refusal, { events: [], capabilities: [] }), '');
  assert.strictEqual(await outcome(markedRefusal, { events: [] }), '');
  assert.strictEqual(await outcome(markedRefusal, { events: [], capabilities: null }), '');
  assert.strictEqual(await outcome(rateLimit, { events: [], capabilities: [] }), '');
  assert.match(await outcome(refusal, { events: [] }), /^s1: osi-server would not answer 503 to a guarded request without capabilities/);
  assert.match(await outcome(accepted, { events: [], capabilities: [] }), /^s1: osi-server would not answer 200 to a guarded request whose capabilities list omits the capability/);
  assert.match(await outcome(accepted, { events: [], capabilities: ['other'] }), /^s1: osi-server would not answer 200/);
  assert.match(await outcome(markedWithdrawal, { events: [], capabilities: [] }), /^s1: osi-server would not answer 200 to a guarded request whose capabilities list omits the capability/);
  assert.match(await outcome(markedWithdrawal, { events: [], capabilities: ['other'] }), /^s1: osi-server would not answer 200/);
  assert.match(await outcome({ route: 'conditional', status: 403 }, { events: [], capabilities: [] }), /^s1: osi-server would not answer 403 to a guarded request whose capabilities list omits the capability/);
  assert.match(await outcome(tooLarge, { events: [], capabilities: [] }), /^s1: osi-server would not answer 400 to a guarded request whose capabilities list omits the capability/);
  assert.match(await outcome(refusal, listed), /^s1: osi-server would not answer 503 to a guarded request with the capability/);
  assert.match(await outcome(markedRefusal, listed), /^s1: osi-server would not answer 503 to a guarded request with the capability/);
});

// ---- Bootstrap, history, token refresh and support requests

const syncToken = (claims) => ['{}', JSON.stringify({ sub: 'farmer', iat: 1795413600, exp: 4070908800, token_use: 'sync', user_id: 1, gateway_device_eui: EUI, capability_report_version: 2, ...claims }), 'synthetic']
  .map((part) => Buffer.from(part).toString('base64url')).join('.');
const answer = (route, base) => (edit, status = 200) => ({ route, status, body: { ...base, ...edit } });
const refresh = answer('refresh', { token: syncToken(), syncTokenExpiresAt: 4070908800000 });
const MIGRATION = { migrated: false, previousGatewayDeviceEuis: [], currentGatewayDeviceEui: EUI };
const REFUSED_ITEM = { type: 'DEVICE', key: 'd', reason: 'no such zone', rejectionCode: null, rejectionClass: null };
const bootstrap = answer('bootstrap', { success: true, applied: 2, skipped: 0, rejected: [], gatewayMigration: MIGRATION, token: syncToken(), syncTokenExpiresAt: 4070908800000, supportedSyncCapabilities: ['conditional_irrigation_v1'] });
const KEY = (n) => `DEVICE_DATA|${EUI}|${n}`;
const result = (n, status = 'APPLIED', reason = null) => ({ historyKey: KEY(n), status, reason });
const batch = (results, edit) => answer('batches', { batchId: '{{batchId}}', tableName: 'device_data', hashVersion: 1, ackedThroughId: 2, ackedThroughKey: KEY(2), recommendedBatchSize: 500, minIntervalMs: 30000, results, phase: 'tail', durableMirrorConfirmed: true })(edit);
const HASH = 'ab'.repeat(32);
const SEGMENT = { tableName: 'device_data', segmentKey: 'd|2026-11-21', serverCanonicalRowCount: 2, serverSyncableRowCount: 2, serverQuarantinedCount: 0, serverTombstoneCount: 0, serverSyncablePayloadHash: HASH, mismatchFields: [], repairRequested: false };
const manifest = (edit, top) => answer('manifests', { stored: 1, matched: true, segments: [{ ...SEGMENT, ...edit }] })(top);
const REPORT = '3c9b1f20-0000-4000-8000-000000007001';
const support = (status, edit) => ({ route: 'support', status, body: { contract_version: 1, server_received_at: at(0), ...edit } });
const TAKEN = { result: 'accepted', status: 'SUBMITTED', human_message: 'Work request received.', request_id: REPORT, state: 'ISSUE_ONLY' };
const KNOWN = { result: 'duplicate', status: 'DUPLICATE_OF', human_message: 'Work request already received.', request_id: REPORT };
const QUARANTINED = { result: 'quarantined', status: 'REJECTED', human_message: 'This gateway cannot submit work requests.', reason: 'gateway_quarantined', request_id: REPORT, state: 'REJECTED' };
const INVALID = { result: 'invalid', status: 'invalid', human_message: 'Work request rejected: consent_public_required', reason: 'consent_public_required' };
const LIMITED = { result: 'rate_limited', status: 'RATE_LIMITED', human_message: 'Too many work requests. Please try again later.', reason: 'source_ip_daily_rate_limited' };
const problemBody = (status, title, detail) => ({ title, status, detail, instance: '/x' });
const MALFORMED = problemBody(400, 'Bad Request', 'Malformed JSON request'), BROKEN = problemBody(500, 'Internal Server Error', 'An unexpected error occurred');

test('refuses bootstrap, history, refresh and support answers osi-server cannot give', () => {
  const good = [refresh(), { route: 'refresh', status: 401 }, { route: 'refresh', status: 403 }, { route: 'refresh', status: 429, body: { error: 'Too many requests. Please try again later.' } }, { route: 'refresh', status: 500, body: BROKEN },
    bootstrap(), { ...bootstrap(), route: 'bootstrapConditional' }, bootstrap({ applied: 1, skipped: 1, rejected: [REFUSED_ITEM] }), { route: 'bootstrap', status: 400, body: { error: 'too_many_previous_gateway_euis' } },
    bootstrap({ gatewayMigration: { ...MIGRATION, migrated: true, previousGatewayDeviceEuis: ['0016C001F1000002'] } }), { route: 'bootstrapConditional', status: 503, body: { error: 'CONDITIONAL_IRRIGATION_UNSUPPORTED' } },
    batch([result(1), result(2, 'DUPLICATE')]), batch([result(1, 'QUARANTINED', 'invalid TIMESTAMP x'), result(2, 'UPDATED'), result(3, 'RETRYABLE_ERROR', 'CannotAcquireLockException')]), batch([result(1, 'QUARANTINED', 'retry_exhausted'), result(2)]), batch([], { ackedThroughId: null, ackedThroughKey: null }),
    batch([result(2, 'APPLIED', 'shadow_only')], { phase: 'shadow' }), batch([result(1, 'REJECTED_PERMANENT', 'hash_mismatch')], { ackedThroughId: null, ackedThroughKey: null }), { route: 'batches', status: 400, body: MALFORMED },
    manifest(), manifest({ mismatchFields: ['syncablePayloadHash'], repairRequested: true }, { matched: false }), { route: 'manifests', status: 403 },
    support(202, TAKEN), support(200, KNOWN), support(403, QUARANTINED), support(400, INVALID), support(429, LIMITED), { route: 'support', status: 500, body: BROKEN }, { route: 'support', status: 502 }];
  const bad = {
    'refresh without expiry': { route: 'refresh', status: 200, body: { token: syncToken() } }, 'expiry not the claim': refresh({ syncTokenExpiresAt: 4070908800001 }), 'opaque token': refresh({ token: 'synthetic' }),
    'login token': refresh({ token: syncToken({ token_use: 'access' }) }), 'expires before issue': refresh({ token: syncToken({ exp: 1 }), syncTokenExpiresAt: 1000 }), 'token of a bad EUI': refresh({ token: syncToken({ gateway_device_eui: 'x' }) }),
    'refresh 400 problem': { route: 'refresh', status: 400, body: MALFORMED }, 'refresh 401 body': { route: 'refresh', status: 401, body: { error: 'x' } }, 'bootstrap 401': { route: 'bootstrap', status: 401 },
    'token of another gateway': bootstrap({ token: syncToken({ gateway_device_eui: '0016C001F1000002' }) }), 'skipped miscounted': bootstrap({ skipped: 1 }), 'no capability': bootstrap({ supportedSyncCapabilities: [] }),
    'migrated from nowhere': bootstrap({ gatewayMigration: { ...MIGRATION, migrated: true } }), 'coded reason without class': bootstrap({ skipped: 1, rejected: [{ ...REFUSED_ITEM, reason: 'ownership_mismatch' }] }), 'not a success': bootstrap({ success: false }),
    'plain bootstrap 503 body': { route: 'bootstrap', status: 503, body: { error: 'CONDITIONAL_IRRIGATION_UNSUPPORTED' } }, 'rate limit on bootstrap': { route: 'bootstrap', status: 429, body: { error: 'Too many requests. Please try again later.' } },
    'literal batch id': batch([result(2)], { batchId: 'x' }), 'row after a stop': batch([result(1, 'REJECTED_PERMANENT', 'hash_mismatch'), result(2)]), 'acked a refused row': batch([result(2, 'RETRYABLE_ERROR', 'CannotAcquireLockException')]),
    'made-up quarantine': batch([result(2, 'QUARANTINED', 'payload is invalid')]), 'made-up refusal': batch([result(1, 'REJECTED_PERMANENT', 'x')], { ackedThroughId: null, ackedThroughKey: null }), 'retry without a class name': batch([result(1), result(2), result(3, 'RETRYABLE_ERROR', 'try again')]),
    'acked too little': batch([result(1), result(2), result(3)]), 'id not of the key': batch([result(2)], { ackedThroughId: 1 }), 'quarantine without reason': batch([result(2, 'QUARANTINED')]), 'duplicate in shadow': batch([result(2, 'DUPLICATE')], { phase: 'shadow' }),
    'shadow reason in the tail': batch([result(2, 'APPLIED', 'shadow_only')]), 'unknown row status': batch([result(2, 'OK')]), 'other batch size': batch([result(2)], { recommendedBatchSize: 250 }),
    'matched with a mismatch': manifest({ mismatchFields: ['syncablePayloadHash'], repairRequested: true }), 'stored miscounted': manifest({}, { stored: 2 }), 'counts do not add up': manifest({ serverQuarantinedCount: 1 }), 'server tombstones': manifest({ serverTombstoneCount: 1 }),
    'accepted as 200': support(200, TAKEN), 'duplicate with state': support(200, { ...KNOWN, state: 'ISSUE_ONLY' }), 'quarantine as 400': support(400, QUARANTINED), 'invalid with other text': support(400, { ...INVALID, human_message: 'x' }),
    'unknown reason': support(400, { ...INVALID, reason: 'x', human_message: 'Work request rejected: x' }), 'reason nothing here checks': support(400, { ...INVALID, reason: 'empty_body', human_message: 'Work request rejected: empty_body' }), 'support 403 empty': { route: 'support', status: 403 }, 'support 400 problem': { route: 'support', status: 400, body: MALFORMED }, 'received at noon': support(202, { ...TAKEN, server_received_at: 'noon' }),
  };
  for (const a of good) cloudHttp.checkAnswer(a);
  for (const [name, a] of Object.entries(bad)) assert.throws(() => cloudHttp.checkAnswer(a), /cloudHttp/, name);
});

// A device_data row as 0.9 sends it, hashed here by the format in osi-server's
// HistoryHashV1.java and not by the stand-in.
const real = (v) => { const b = Buffer.alloc(8); b.writeDoubleBE(v); return b.toString('hex'); };
function row(n, payload, columns) {
  const p = { id: n, deveui: 'A840410000000001', recorded_at: '2026-11-21T06:00:00.000Z', swt_1: 21.5, swt_2: 25, dendro_valid: null, ...payload };
  const c = { id: String(n), swt_1: real(p.swt_1), swt_2: real(p.swt_2), ...columns };
  const text = `{"hashVersion":1,"tableName":"device_data","historyKey":"${KEY(n)}","columns":[["id","INTEGER","${c.id}"],["deveui","TEXT","${p.deveui}"],["recorded_at","TIMESTAMP","2026-11-21T06:00:00.000Z"],["swt_1","REAL","${c.swt_1}"],["swt_2","REAL","${c.swt_2}"],["dendro_valid","BOOLEAN",${c.dendro_valid ?? null}]]}`;
  return { historyKey: KEY(n), payloadHash: crypto.createHash('sha256').update(text).digest('hex'), payload: p };
}

test('a batch answer quarantines, refuses or orders only the rows osi-server would', async () => {
  const misfit = async (results, rows, edit) => {
    const accepted = results.filter((r) => !['REJECTED_PERMANENT', 'RETRYABLE_ERROR'].includes(r.status)).at(-1)?.historyKey ?? null;
    const id = accepted && Number(accepted.split('|').at(-1));
    return (await problemsOf(async (s) => {
      s.arm('s1', [batch(results, { ackedThroughKey: accepted, ackedThroughId: Number.isInteger(id) ? id : null, ...edit })]);
      await send(s.port, 'POST', '/api/v1/sync/edge/history/batches', { body: JSON.stringify({ batchId: 'mb1x2y3z-device_data', tableName: 'device_data', hashVersion: 1, phase: 'tail', rows, ...edit }) });
      await s.drain(); s.take();
    })).join().replace('s1: osi-server would not answer ', '');
  };
  // A row and hash computed outside this repository, in the review of e9245f05b.
  const reviewed = { historyKey: KEY(3), payloadHash: 'b6c9e7b274fe402f812c87eb1314ee6960b8c41786c7bd4c0c9e47eea85549de', payload: { id: 3, deveui: 'A840410000000001', recorded_at: '2026-11-21T12:00:00.000Z', swt_1: 22, swt_2: 29.5, dendro_valid: null } };
  const mismatch = (n) => result(n, 'REJECTED_PERMANENT', 'hash_mismatch');
  assert.strictEqual(await misfit([result(3)], [reviewed]), '');
  assert.strictEqual(await misfit([mismatch(3)], [reviewed]), `REJECTED_PERMANENT hash_mismatch for ${KEY(3)}, which is sound`);
  assert.strictEqual(await misfit([mismatch(1)], [{ ...row(1), payloadHash: HASH }]), '');
  assert.strictEqual(await misfit([result(1)], [{ ...row(1), payloadHash: HASH }]), `APPLIED null for ${KEY(1)}, which is REJECTED_PERMANENT hash_mismatch`);
  // Values the server reads although 0.9 cannot hash them, and the other way round.
  assert.strictEqual(await misfit([result(1)], [row(1, { dendro_valid: 'TRUE' }, { dendro_valid: true })]), '');
  const sqlTime = 'invalid TIMESTAMP 2026-11-21 06:00:00', timed = row(1, { recorded_at: '2026-11-21 06:00:00' });
  assert.strictEqual(await misfit([result(1, 'QUARANTINED', sqlTime)], [timed]), '');
  assert.strictEqual(await misfit([result(1, 'QUARANTINED', sqlTime)], [row(1)]), `QUARANTINED ${sqlTime} for ${KEY(1)}, which is sound`);
  assert.strictEqual(await misfit([result(1)], [timed]), `APPLIED null for ${KEY(1)}, which is QUARANTINED ${sqlTime}`);
  assert.strictEqual(await misfit([result(1, 'QUARANTINED', 'invalid BOOLEAN 2')], [row(1, { dendro_valid: 2 })]), '');
  assert.strictEqual(await misfit([result(1, 'RETRYABLE_ERROR', 'CannotAcquireLockException')], [row(1)]), '', 'storage can fail for any row');
  // Order: one result, permanent, for the first row that is not after the one before it.
  const order = (n, status = 'REJECTED_PERMANENT') => result(n, status, 'out_of_order_history_key'), rows = [row(2), row(10), row(9), row(1)];
  assert.strictEqual(await misfit([order(9)], rows), '');
  for (const wrong of [[order(1)], [order(10)], [mismatch(9)], [result(2)], [result(2), order(10)]]) assert.match(await misfit(wrong, rows), new RegExp(`first row out of order is DEVICE_DATA.*[|]9$`));
  assert.match(await misfit([order(2)], [row(1), row(2)]), /out of order is undefined$/);
  assert.throws(() => cloudHttp.checkAnswer(batch([order(2, 'RETRYABLE_ERROR')], { ackedThroughId: null, ackedThroughKey: null })), /cloudHttp/, 'permanent only');
  const day = (d) => `DENDRO_DAILY|A840410000000001|2026-11-${d}`, daily = { tableName: 'dendrometer_daily', ackedThroughId: null };
  assert.strictEqual(await misfit([{ historyKey: day(20), status: 'REJECTED_PERMANENT', reason: 'out_of_order_history_key' }], [{ historyKey: day(21) }, { historyKey: day(20) }], daily), '', 'by text');
});

test('an answer must fit the request that arrived, and a batch answer echoes its id', async () => {
  const PATHS = { bootstrap: '/api/v1/sync/edge/bootstrap', bootstrapConditional: '/api/v1/sync/edge/bootstrap/conditional-irrigation-v1', batches: '/api/v1/sync/edge/history/batches', manifests: '/api/v1/sync/edge/history/manifests', support: '/api/v1/support/edge/work-requests' };
  let answered;
  const misfit = async (a, body) => (await problemsOf(async (s) => {
    s.arm('s1', [a]);
    answered = JSON.parse((await send(s.port, 'POST', PATHS[a.route], { body: JSON.stringify(body) })).text);
    await s.drain(); s.take();
  })).join().replace('s1: osi-server would not answer ', '');
  const sent = { gatewayDeviceEui: EUI, users: [{}], devices: [{}] }, listed = { ...sent, gatewayIdentity: { syncCapabilities: ['conditional_irrigation_v1'] } };
  assert.strictEqual(await misfit(bootstrap(), sent), '');
  assert.strictEqual(await misfit(bootstrap({ applied: 1, skipped: 1, rejected: [REFUSED_ITEM] }), sent), '');
  assert.strictEqual(await misfit(bootstrap(), { ...sent, sensorData: [{}] }), '2 applied and 0 rejected items to a bootstrap with 3');
  assert.strictEqual(await misfit(bootstrap(), { ...sent, gatewayDeviceEui: 'x' }), 'a bootstrap of another gateway');
  assert.strictEqual(await misfit({ ...bootstrap(), route: 'bootstrapConditional' }, listed), '');
  assert.match(await misfit({ ...bootstrap(), route: 'bootstrapConditional' }, sent), /^200 to a guarded request without/);
  assert.match(await misfit({ ...bootstrap(), route: 'bootstrapConditional' }, { ...sent, gatewayIdentity: { syncCapabilities: [' conditional_irrigation_v1 '] } }), /^200 to a guarded request without/, 'not trimmed');
  assert.strictEqual(await misfit({ ...bootstrap(), route: 'bootstrapConditional' }, { ...sent, gatewayIdentity: { syncCapabilities: [null, 'Conditional_Irrigation_V1'] } }), '', 'any case');
  const request = (keys, edit) => ({ batchId: 'mb1x2y3z-device_data', tableName: 'device_data', hashVersion: 1, phase: 'tail', rows: keys.map((n) => row(n)), ...edit });
  const two = batch([result(1), result(2)]);
  assert.strictEqual(await misfit(two, request([1, 2])), '');
  assert.strictEqual(answered.batchId, 'mb1x2y3z-device_data');
  assert.strictEqual(await misfit(two, request([1, 3])), 'results for other rows');
  assert.strictEqual(await misfit(two, request([1, 2, 3])), '2 results to a batch with 3 rows');
  assert.strictEqual(await misfit(batch([result(1), result(2), result(3, 'RETRYABLE_ERROR', 'CannotAcquireLockException')]), request([1, 2, 3, 4])), '');
  assert.strictEqual(await misfit(two, request([1, 2], { phase: 'backfill' })), 'phase tail to a batch with backfill');
  const segment = { tableName: 'device_data', segmentKey: 'd|2026-11-21', canonicalRowCount: 2, syncableRowCount: 2, quarantinedCount: 0, tombstoneCount: 0, syncablePayloadHash: HASH };
  assert.strictEqual(await misfit(manifest(), { segments: [segment] }), '');
  assert.match(await misfit(manifest(), { segments: [{ ...segment, syncableRowCount: 3 }] }), /^mismatch \[\] where \[syncableRowCount\] differ/);
  assert.strictEqual(await misfit(manifest(), { segments: [] }), '1 segments to a manifest with 0');
  const report = { contract_version: 1, request_id: REPORT, gateway_device_eui: EUI, consent_public: true };
  assert.strictEqual(await misfit(support(202, TAKEN), report), '');
  assert.strictEqual(await misfit(support(202, TAKEN), { ...report, request_id: 'other' }), 'a work request that was not sent');
  // A refusal must be the one the report's own fields earn.
  assert.strictEqual(await misfit(support(400, INVALID), report), '400 consent_public_required to a report that meets the public contract');
  for (const consent_public of [false, null, undefined, 'true', 1]) assert.strictEqual(await misfit(support(400, INVALID), { ...report, consent_public }), '', String(consent_public));
  assert.strictEqual(await misfit(support(202, TAKEN), { ...report, consent_public: false }), '202 accepted to a report with consent_public_required');
  assert.strictEqual(await misfit(support(403, QUARANTINED), { ...report, consent_public: false }), '403 gateway_quarantined to a report with consent_public_required');
  assert.strictEqual(await misfit(support(400, INVALID), { ...report, gateway_device_eui: ' ', consent_public: false }), '400 consent_public_required to a report with gateway_device_eui_required');
  assert.strictEqual(await misfit(support(429, LIMITED), { ...report, consent_public: false }), '', 'counted before the report is read');
});

test('a support delivery can only be started towards the loopback stand-in', () => {
  const run = (step, top) => cloudHttp.checkScenarios([{ name: 's', cloudHttp: true, steps: [{ id: 'x', ...step }], ...top }]);
  run({ timer: 'support-delivery-tick' });
  run({ sql: "UPDATE users SET server_url='{{cloudHttp}}'; UPDATE users SET server_url='http://127.0.0.1:9/';" });
  assert.throws(() => run({ timer: 'support-delivery-tick' }, { cloudHttp: undefined }), /support-delivery-tick needs "cloudHttp": true/);
  for (const url of ['https://server.example.test', 'http://192.0.2.1:80', 'http://127.0.0.1.example.test', 'HTTPS://server.example.test', 'http://127.0.0.1@example.test', 'mqtts://server.example.test']) {
    assert.throws(() => run({ sql: `UPDATE users SET server_url='${url}'` }), /address outside loopback/, url);
  }
  assert.strictEqual(cloudHttp.env('http://127.0.0.1:4000').OSI_CLOUD_SERVER_URL, 'http://127.0.0.1:4000');
  for (const url of ['https://server.example.test', '', undefined]) assert.throws(() => cloudHttp.env(url), /not a loopback address/);
  // The recorder stops there too, before it starts a backend.
  const out = fs.mkdtempSync(path.join(require('node:os').tmpdir(), 'cloud-http-'));
  try {
    fs.writeFileSync(path.join(out, 's.json'), JSON.stringify({ name: 's', steps: [{ id: 'x', timer: 'support-delivery-tick' }] }));
    const r = spawnSync(process.execPath, [path.join(__dirname, '../record.js'), '--out', path.join(out, 'rec'), path.join(out, 's.json')], { encoding: 'utf8' });
    assert.deepStrictEqual([r.status, /support-delivery-tick needs/.test(r.stderr), fs.readdirSync(path.join(out, 'rec/run'))], [2, true, []]);
  } finally { fs.rmSync(out, { recursive: true }); }
});

test('a history batch id is normalised only by its clock part, and the cursor must keep the id that was sent', () => {
  const id = (ms, table = 'device_data') => ms.toString(36) + '-' + table;
  const UUIDS = [1, 2, 3].map((n) => `5a1c0d7e-2b34-4c56-8d78-9e0f1a2b3c0${n}`);
  const cassette = (sent, kept, field = 'last_batch_id', { path = '/api/v1/sync/edge/history/batches', uuids = UUIDS.slice(0, 1) } = {}) => ({ steps: [{ id: 's', kind: 'timer', cloudHttp: [{ method: 'POST', path, headers: {}, body: { batchId: sent, request_id: uuids.at(-1) } }],
    db: { users: { added: uuids.map((user_uuid, i) => ({ __rowid: i, user_uuid })), removed: [], changed: [] }, sync_history_cursors: { added: [], removed: [], changed: [{ __rowid: 1, cols: { [field]: { from: null, to: kept } } }] } } }] });
  const A = 1795413600000, B = A + 86400000;
  const same = (a, b) => compare(a, b).pass;
  assert.strictEqual(same(cassette(id(A), id(A)), cassette(id(B), id(B))), true);
  assert.strictEqual(same(cassette(id(A), id(A)), cassette(id(B), id(B + 1))), false, 'cursor keeps another id');
  assert.strictEqual(same(cassette(id(A), id(A)), cassette(id(B, 'irrigation_events'), id(B, 'irrigation_events'))), false, 'table');
  assert.strictEqual(same(cassette(id(A), id(A)), cassette(id(5), id(5))), false, 'not a clock');
  assert.strictEqual(same(cassette(id(A), id(A), 'last_error'), cassette(id(B), id(B), 'last_error')), false, 'another column');
  assert.strictEqual(same(cassette(id(A), null, 'last_batch_id', { path: '/x' }), cassette(id(B), null, 'last_batch_id', { path: '/x' })), false, 'another request');
  // One side saw more UUIDs before: only that is reported, not the batch id too.
  const failures = compare(cassette(id(A), id(A), 'last_batch_id', { uuids: UUIDS }), cassette(id(B), id(B))).results[0].failures;
  assert.deepStrictEqual(failures.map((f) => [f.area, f.path]), [['db', '$.users.added.1'], ['cloudHttp', '$.0.body.request_id']]);
});

test('the moved-farm check finds a lost, repeated, swapped or changed row', () => {
  const reading = (id, swt_1) => ({ __rowid: id, id, deveui: 'A840410000000001', recorded_at: `2026-11-21T0${id}:00:00.000Z`, swt_1 });
  const sent = ({ deveui, recorded_at, swt_1 }) => ({ device_eui: deveui, recorded_at, swt_1 });
  const [old, a, b] = [reading(1, 20), reading(2, 21), reading(3, 22)];
  const problems = (first, repeat = first, history = [old], again = history) => check({ steps: [['linked-gateway', { db: { device_data: { added: [old, a, b] } } }],
    ...[['bootstrap-answer-lost', { sensorData: first }], ['bootstrap-repeat', { sensorData: repeat }], ...[history, again].map((rows, i) => [['batch-answer-lost', 'batch-repeat'][i], { tableName: 'device_data', rows: rows.map(({ __rowid, ...payload }) => ({ payload })) }])]
      .map(([id, body]) => [id, { cloudHttp: [{ body }] }])].map(([id, s]) => ({ id: 's/' + id, ...s })) });
  assert.deepStrictEqual(problems([a, b].map(sent)), []);
  assert.match(problems([a].map(sent)).join(), /first device_data .*03:00.*: sent 0 times/);
  assert.match(problems([a, a].map(sent)).join(), /02:00.*sent 2 times.*03:00.*sent 0 times/, 'a repeated row in place of a lost one');
  assert.match(problems([a, b].map(sent), [b, a].map(sent)).join(), /the two bootstraps differ/);
  assert.match(problems([sent(a), { ...sent(b), swt_1: 9 }]).join(), /swt_1 22 sent as 9/);
  assert.match(problems([old, a, b].map(sent)).join(), /01:00.*sent 2 times/, 'in the bootstrap and in the batch');
  assert.match(problems([a, b].map(sent), undefined, [{ ...old, swt_1: 9 }]).join(), /swt_1 20 sent as 9 in the batch/);
  assert.match(problems([a, b].map(sent), undefined, []).join(), /01:00.*sent 0 times/);
});

test('every committed cloud-http scenario passes the check that runs before a backend starts', () => {
  const dir = path.join(__dirname, '../scenarios/cloud-http');
  const scenarios = fs.readdirSync(dir).map((f) => JSON.parse(fs.readFileSync(path.join(dir, f), 'utf8')));
  assert.ok(scenarios.length && scenarios.every((s) => s.cloudHttp === true));
  cloudHttp.checkScenarios(scenarios, (v) => expandDeep(v, makeExpander(Date.now())));
});

test('a malformed scenario is refused before anything starts', () => {
  const poll = { id: 'poll', timer: 'sync-pending-commands', cloudHttp: [EMPTY_POLL] };
  const scenario = (step, top) => ({ name: 's', cloudHttp: true, steps: [{ ...poll, ...step }], ...top });
  cloudHttp.checkScenarios([scenario(), scenario({ cloudHttp: undefined }, { cloudHttp: undefined })]);
  const bad = {
    'cloudHttp a string': scenario({}, { cloudHttp: 'true' }), 'cloudHttp an object': scenario({}, { cloudHttp: {} }), 'answers without opt-in': scenario({}, { cloudHttp: undefined }),
    'answers not a list': scenario({ cloudHttp: EMPTY_POLL }), 'answers a string': scenario({ cloudHttp: 'pending' }), 'bad answer': scenario({ cloudHttp: [{ route: 'x' }] }),
    'timer a list': scenario({ timer: ['sync-pending-commands'] }), 'timer unknown': scenario({ timer: 'x' }), 'timer inherited': scenario({ timer: 'toString' }), 'timer a comment': scenario({ timer: '_comment' }),
    'restart a string': scenario({ restart: 'yes' }), 'restart without cloudHttp': scenario({ cloudHttp: undefined, restart: true }, { cloudHttp: undefined }),
  };
  for (const [name, s] of Object.entries(bad)) assert.throws(() => cloudHttp.checkScenarios([s]), Error, name);
  // The recorder itself stops there: no run output beyond its empty directory.
  const out = fs.mkdtempSync(path.join(require('node:os').tmpdir(), 'cloud-http-'));
  try {
    fs.writeFileSync(path.join(out, 's.json'), JSON.stringify(bad['timer a list']));
    const r = spawnSync(process.execPath, [path.join(__dirname, '../record.js'), '--out', path.join(out, 'rec'), path.join(out, 's.json')], { encoding: 'utf8' });
    assert.strictEqual(r.status, 2);
    assert.match(r.stderr, /unknown timer|"timer" must be a string/);
    assert.deepStrictEqual(fs.readdirSync(path.join(out, 'rec/run')), []);
  } finally { fs.rmSync(out, { recursive: true }); }
});

test('date tokens take minutes and seconds', () => {
  const expand = makeExpander(Date.parse('2026-11-23T06:00:00.000Z'));
  assert.strictEqual(expand('{{datetime:-6m}} {{datetime:+30s}} {{datetime:-1h}} {{date:+1}}'), '2026-11-23T05:54:00.000Z 2026-11-23T06:00:30.000Z 2026-11-23T05:00:00.000Z 2026-11-24');
});

test('a replay is refused where a non-loopback interface exists', () => {
  const lo = [{ address: '127.0.0.1', internal: true }];
  cloudHttp.requireLoopbackOnly({ lo });
  assert.throws(() => cloudHttp.requireLoopbackOnly({ lo, eth0: [{ address: '192.0.2.1', internal: false }] }), /loopback-only.*eth0/);
});

test('the comparator fails on every changed part of a request, on order and on script problems', () => {
  const request = () => ({ method: 'POST', path: '/api/v1/sync/edge/events', headers: { authorization: 'Bearer t', 'x-osi-sync-protocol': '2' }, body: { events: [{ syncVersion: 4 }] } });
  const cassette = (edit = () => {}) => {
    const step = { id: 's', kind: 'timer', db: {}, cloudHttp: [request(), { ...request(), body: { events: [] } }] };
    edit(step);
    return { steps: [step] };
  };
  assert.strictEqual(compare(cassette(), cassette()).pass, true);
  const edits = {
    method: (s) => { s.cloudHttp[0].method = 'PUT'; },
    path: (s) => { s.cloudHttp[0].path += '/conditional-irrigation-v1'; },
    'header missing': (s) => { delete s.cloudHttp[0].headers['x-osi-sync-protocol']; },
    token: (s) => { s.cloudHttp[0].headers.authorization = 'Bearer other'; },
    body: (s) => { s.cloudHttp[0].body.events[0].syncVersion = 5; },
    order: (s) => { s.cloudHttp.reverse(); },
    'request missing': (s) => { s.cloudHttp.pop(); },
    'request repeated': (s) => { s.cloudHttp.push(request()); },
  };
  for (const [name, edit] of Object.entries(edits)) assert.strictEqual(compare(cassette(), cassette(edit)).pass, false, name);
  const run = compare(cassette(), { ...cassette(), cloudHttpProblems: ['after s: unscripted request GET /x'] });
  assert.deepStrictEqual([run.pass, run.passed, run.total], [false, 1, 2]);
});

// In a private namespace with only loopback, like a replay: a request to the
// stand-in succeeds, then the named destination is dialled and refused.
const DIAL = `const net = require('node:net'), dns = require('node:dns'), c = require(process.argv[1]);
(async () => {
  c.requireLoopbackOnly();
  const before = c.outboundCounters(), s = await c.start();
  await fetch(s.url + '/x');
  const [kind, target] = process.argv.slice(2);
  if (kind === 'dial') await new Promise((r) => net.connect(443, target).once('error', r));
  if (kind === 'lookup') await new Promise((r) => dns.lookup(target, r));
  await s.stop();
  console.log(JSON.stringify(c.outboundSince(before)));
})();`;
const inNamespace = (...args) => spawnSync('unshare', ['-Urn', 'sh', '-c', 'ip link set lo up && exec "$@"', 'sh', process.execPath, '-e', DIAL, path.join(__dirname, '../lib/cloud-http.js'), ...args], { encoding: 'utf8' });
const noNamespace = inNamespace('none').status !== 0 && 'no unprivileged network namespace here';

test('one refused dial outside loopback fails an otherwise matching replay', { skip: noNamespace }, () => {
  const cassette = (problems) => ({ steps: [{ id: 's', kind: 'timer', db: {}, cloudHttp: [] }], ...(problems.length && { cloudHttpProblems: problems }) });
  const outcome = (...args) => { const problems = JSON.parse(inNamespace(...args).stdout); return [compare(cassette([]), cassette(problems)).pass, problems.join()]; };
  assert.deepStrictEqual(outcome('none'), [true, '']);
  assert.deepStrictEqual(outcome('dial', '127.0.0.1'), [true, '']);
  assert.deepStrictEqual(outcome('dial', '192.0.2.1'), [false, 'outbound attempt outside loopback: IpOutNoRoutes rose by 1']);
  assert.deepStrictEqual(outcome('dial', '2001:db8::1'), [false, 'outbound attempt outside loopback: Ip6OutNoRoutes rose by 1']);
});

test('the kernel counters are read by name, and a missing one is an error', () => {
  const files = { '/proc/net/snmp': 'Ip: Forwarding OutNoRoutes\nIp: 1 7\nUdp: InDatagrams NoPorts\nUdp: 5 2\n', '/proc/net/snmp6': 'Ip6OutNoRoutes \t 3\nUdp6NoPorts 0\n' };
  const counters = cloudHttp.outboundCounters((f) => files[f]);
  assert.deepStrictEqual(counters, { IpOutNoRoutes: 7, Ip6OutNoRoutes: 3, UdpNoPorts: 2, Udp6NoPorts: 0 });
  assert.deepStrictEqual(cloudHttp.outboundSince(counters, { ...counters, UdpNoPorts: 4 }), ['outbound attempt outside loopback: UdpNoPorts rose by 2']);
  assert.throws(() => cloudHttp.outboundCounters((f) => (f.endsWith('6') ? '' : files[f])), /Ip6OutNoRoutes is missing/);
});

const DELIVERY = 'History batch delivery failed';
test('the error text of a history batch may differ only where the cloud did not take the batch', () => {
  const RESET = 'read ECONNRESET', A = 1795413600000, B = A + 86400000;
  const id = (ms) => ms.toString(36) + '-device_data', path = '/api/v1/sync/edge/history/batches';
  const DROP = { route: 'batches', drop: true }, HANG = { route: 'batches', hang: true }, OK = { route: 'batches', status: 200 };
  // One step per entry: its answer, and the cursor's last_error [from, to] if it changed.
  const cassette = (ms, steps, { table = 'sync_history_cursors', column = 'last_error', extra = {}, unbound } = {}) => ({
    scenarios: [{ name: 'c', steps: steps.map(([answer], i) => ({ id: 's' + i, ...(answer && { cloudHttp: [answer] }) })) }],
    steps: steps.map(([answer, text], i) => ({ id: 'c/s' + i, kind: 'timer', cloudHttp: answer ? [{ method: 'POST', path, headers: {}, body: { batchId: id(ms + i) } }] : [],
      db: { [table]: { added: [], removed: [], changed: [{ __rowid: 1, cols: { last_batch_id: { from: null, to: unbound || id(ms + i) }, ...(text && { [column]: { from: text[0], to: text[1] } }), ...extra } }] } } })) });
  const same = (theirs, ours, eo, ao = eo) => compare(cassette(A, theirs, eo), cassette(B, ours, ao)).pass;
  const lost = (answer, was, go, eo, ao) => same([[answer, [null, was]]], [[answer, [null, go]]], eo, ao);
  for (const answer of [DROP, HANG, { route: 'batches', status: 403 }, { route: 'batches', status: 500 }, { route: 'batches', status: 503 }]) assert.strictEqual(lost(answer, RESET, DELIVERY), true, JSON.stringify(answer));
  for (const status of [200, 204, 299]) assert.strictEqual(lost({ route: 'batches', status }, RESET, DELIVERY), false, 'answered with ' + status);
  assert.strictEqual(lost(undefined, RESET, DELIVERY), false, 'no batch in this step');
  assert.strictEqual(lost({ route: 'manifests', drop: true }, RESET, DELIVERY), false, 'another route');
  for (const go of [DELIVERY + '.', DELIVERY.toLowerCase(), 'delivery failed', '', null]) assert.strictEqual(lost(DROP, RESET, go), false, 'Go keeps ' + go);
  for (const was of ['', null, 0]) assert.strictEqual(lost(DROP, was, DELIVERY), false, '0.9 keeps ' + was);
  assert.strictEqual(lost(DROP, DELIVERY, RESET), false, 'the texts swapped');
  for (const column of ['last_shadow_error', 'state']) assert.strictEqual(lost(DROP, RESET, DELIVERY, { column }), false, column);
  for (const table of ['sync_history_dirty_keys', 'sync_outbox']) assert.strictEqual(lost(DROP, RESET, DELIVERY, { table }), false, table);
  assert.strictEqual(lost(DROP, RESET, DELIVERY, {}, { extra: { retry_count: { from: 0, to: 2 } } }), false, 'another column differs too');
  assert.strictEqual(lost(DROP, RESET, DELIVERY, { unbound: id(A + 9) }, { unbound: id(B + 9) }), false, 'the row of another batch');
  // The old value of the retry is read only as the text read when it was written.
  const retry = (was, go, first = DROP) => same([[first, [null, RESET]], [OK, [was, null]]], [[first, [null, DELIVERY]], [OK, [go, null]]]);
  assert.strictEqual(retry(RESET, DELIVERY), true);
  assert.strictEqual(retry(RESET, null), false, 'NULL in from on the Go side');
  assert.strictEqual(retry(null, DELIVERY), false, 'NULL in from on the 0.9 side');
  assert.strictEqual(retry(RESET, 'other'), false, 'another Go text in from');
  assert.strictEqual(retry('permanent: x', DELIVERY), false, 'another 0.9 text in from than the one read');
  // The accepted text belongs to one cursor in one scenario.
  const between = (edit) => {
    const run = (ms, text) => { const c = cassette(ms, [[DROP, [null, text]], [undefined], [OK, [text, null]]]); edit(c); return c; };
    return compare(run(A, RESET), run(B, DELIVERY)).results.map((s) => s.pass);
  };
  const cursors = (c) => c.steps[1].db.sync_history_cursors;
  assert.deepStrictEqual(between((c) => { cursors(c).changed = []; }), [true, true, true]);
  for (const column of ['table_name', 'peer_node']) assert.deepStrictEqual(between((c) => { cursors(c).changed = [{ __rowid: 1, cols: { [column]: { from: 'a', to: 'b' } } }]; }), [true, false, false], column);
  assert.deepStrictEqual(between((c) => { Object.assign(cursors(c), { removed: [{ __rowid: 1, last_error: 'same' }], changed: [] }); }), [true, true, false], 'removed');
  assert.deepStrictEqual(between((c) => { Object.assign(cursors(c), { added: [{ __rowid: 1, last_error: DELIVERY }], changed: [] }); }), [true, true, false], 'another row under the same rowid');
  assert.deepStrictEqual(between((c) => { cursors(c).changed = []; c.scenarios.push({ name: 'd', steps: [{ ...c.scenarios[0].steps.pop(), id: 's0' }] }); c.steps[2].id = 'd/s0'; }), [true, true, false], 'the next scenario');
  assert.strictEqual(same([[OK, [RESET, null]]], [[OK, [DELIVERY, null]]]), false, 'a from nobody saw written');
  // from and to are read apart, and a text that was not read is not read later.
  const other = compare(cassette(A, [[DROP, [null, RESET]], [OK, [RESET, 'permanent: x']], [OK, ['permanent: x', null]]]), cassette(B, [[DROP, [null, DELIVERY]], [OK, [DELIVERY, null]], [OK, [DELIVERY, null]]]));
  assert.deepStrictEqual(other.results.map(({ failures: [f] }) => f && [f.path.split('.').at(-1), f.expected, f.actual]), [undefined, ['to', 'permanent: x', null], ['from', 'permanent: x', DELIVERY]]);
  // Refused texts are reported as recorded, also where only one side's row belongs to another batch.
  const reported = (theirs, ours, eo, ao) => { const { failures: [f] } = compare(cassette(A, theirs, eo), cassette(B, ours, ao)).results.at(-1); return [f.path.split('.').at(-1), f.expected, f.actual]; };
  assert.deepStrictEqual(reported([[DROP, [null, RESET]]], [[DROP, [null, DELIVERY]]], { unbound: id(A + 9) }), ['to', RESET, DELIVERY]);
  assert.deepStrictEqual(reported([[DROP, [null, RESET]]], [[DROP, [null, DELIVERY]]], {}, { unbound: id(B + 9) }), ['to', RESET, DELIVERY]);
  assert.deepStrictEqual(reported([[DROP, [null, RESET]], [OK, [RESET, null]]], [[DROP, [null, DELIVERY]], [OK, ['other', null]]]), ['from', RESET, 'other']);
  assert.strictEqual(compare(cassette(A, [[DROP, [null, RESET]]]), cassette(B, [[DROP, [null, 'x']]])).results[0].failures[0].expected, RESET);
  // Go's text stays the same from one failure to the next, so its diff leaves it out.
  assert.strictEqual(same([[{ route: 'batches', status: 500 }, [null, DELIVERY]], [HANG, [DELIVERY, RESET]], [OK, [RESET, null]]], [[{ route: 'batches', status: 500 }, [null, DELIVERY]], [HANG], [OK, [DELIVERY, null]]]), true);
  assert.strictEqual(same([[HANG, [null, RESET]]], [[HANG]]), false, 'Go keeps no text at all');
});

test('a history repair state may leave out budgetFailures only for the number 0', () => {
  const KEY1 = 'history_repair_segment:["device_data","d|2026-11-21"]', state = { version: 2, round: 0, lastExamined: { order: 1 } };
  const side = (value, { key = KEY1, how = 'added' } = {}) => {
    const text = typeof value === 'string' ? value : JSON.stringify(value), old = JSON.stringify({ ...state, round: 9, budgetFailures: 0 });
    const db = (added, changed, removed = []) => ({ app_settings: { added, removed, changed } });
    const steps = { added: [db([{ __rowid: 4, key, value: text }], [])], removed: [db([], [], [{ __rowid: 4, key, value: text }])],
      from: [db([{ __rowid: 4, key, value: old }], []), db([], [{ __rowid: 4, cols: { value: { from: text, to: old } } }])],
      to: [db([{ __rowid: 4, key, value: old }], []), db([], [{ __rowid: 4, cols: { value: { from: old, to: text } } }])],
      unseen: [db([], [{ __rowid: 4, cols: { value: { from: null, to: text } } }])] }[how];
    return { steps: steps.map((d, i) => ({ id: 's' + i, kind: 'timer', cloudHttp: [], db: d })) };
  };
  const same = (e, a, o) => compare(side(e, o), side(a, o)).pass;
  for (const how of ['added', 'removed', 'from', 'to']) {
    assert.strictEqual(same(state, { ...state, budgetFailures: 0 }, { how }), true, how);
    for (const budgetFailures of [1, -1, null, '0', '', false, [], {}]) assert.strictEqual(same(state, { ...state, budgetFailures }, { how }), false, `${how} ${JSON.stringify(budgetFailures)}`);
    assert.strictEqual(same({ ...state, budgetFailures: 1 }, { ...state, budgetFailures: 0 }, { how }), false, how + ' 1 against 0');
    for (const key of ['history_manifest_cursor', 'history_repair_segment', 'x:history_repair_segment:y', 'History_repair_segment:x']) assert.strictEqual(same(state, { ...state, budgetFailures: 0 }, { how, key }), false, `${how} ${key}`);
    assert.strictEqual(same(state, { ...state, budgetFailures: 0, round: 1 }, { how }), false, how + ' another key differs');
    assert.strictEqual(same(state, { ...state, budget: 0 }, { how }), false, how + ' another key is missing');
    assert.strictEqual(same(state, { ...state, lastExamined: { order: 1, budgetFailures: 0 } }, { how }), false, how + ' below the top level');
  }
  assert.strictEqual(same(state, { ...state, budgetFailures: 0 }, { how: 'unseen' }), false, 'a row whose key was not seen');
  assert.strictEqual(same('[]', '[{"budgetFailures":0}]'), false, 'not an object');
  // A value that is not rewritten follows its row to another key.
  const ORDINARY = 'history_manifest_cursor';
  const renamed = (value, from, to, names = ['c', 'c']) => ({ scenarios: [...new Set(names)].map((name) => ({ name, steps: [{ id: 's0' }, { id: 's1' }] })),
    steps: [{ added: [{ __rowid: 4, key: from, value }], removed: [], changed: [] }, { added: [], removed: [], changed: [{ __rowid: 4, cols: { key: { from, to } } }] }]
      .map((app_settings, i) => ({ id: `${names[i]}/s${i}`, kind: 'sql', cloudHttp: [], db: { app_settings } })) });
  const rename = (theirs, ours, ...how) => compare(renamed(theirs, ...how), renamed(ours, ...how)).results.map((s) => s.pass);
  const NONE = '{}', ZERO = '{"budgetFailures":0}', PREFIX = 'history_repair_segment:x';
  assert.deepStrictEqual(rename(NONE, ZERO, PREFIX, ORDINARY), [true, false], 'out of the prefix');
  assert.deepStrictEqual(rename(ZERO, NONE, PREFIX, ORDINARY), [true, false], 'out of the prefix, the other way round');
  assert.deepStrictEqual(rename(NONE, ZERO, PREFIX, PREFIX + 'y'), [true, true], 'within the prefix');
  assert.deepStrictEqual(rename(NONE, NONE, PREFIX, ORDINARY), [true, true], 'equal values');
  assert.deepStrictEqual(rename(ZERO, ZERO, PREFIX, ORDINARY), [true, true], 'equal values');
  assert.deepStrictEqual(rename(NONE, ZERO, ORDINARY, PREFIX), [false, false], 'into the prefix');
  assert.deepStrictEqual(rename(NONE, ZERO, PREFIX, ORDINARY, ['c', 'd']), [true, false], 'in the next scenario, where the value was not seen');
});

test('D3: only the answer text after the same kind and HTTP status may differ in last_error', () => {
  const long = 'transport: {"statusCode":403,"payload":{"error":"x"}}', dead = 'dead_letter: http 400 {"payload":{"title":"Bad Request"}}';
  const cassette = (to, { from = null, table = 'command_ack_outbox', cols = {} } = {}) => ({ steps: [{ id: 's', kind: 'timer', cloudHttp: [],
    db: { [table]: { added: [], removed: [], changed: [{ __rowid: 1, cols: { last_error: { from, to }, ...cols } }] } } }] });
  const same = (e, a, eo, ao = eo) => compare(cassette(e, eo), cassette(a, ao)).pass;
  assert.strictEqual(same(long, 'transport: http 403'), true);
  assert.strictEqual(same('transport: {"statusCode":0,"payload":null}', 'transport: http 0'), true);
  assert.strictEqual(same(dead, 'dead_letter: http 400', { from: long }, { from: 'transport: http 403' }), true);
  assert.strictEqual(same(long, 'transport: http 500'), false, 'status');
  assert.strictEqual(same(dead, 'dead_letter: http 403'), false, 'status of a dead letter');
  assert.strictEqual(same(long, 'dead_letter: http 403'), false, 'kind');
  assert.strictEqual(same(long, 'transport: http 403 x'), false, 'foreign text on the Go side');
  assert.strictEqual(same('transport: http 403', long), false, 'the long form on the Go side');
  assert.strictEqual(same(long, null), false, 'no error kept');
  assert.strictEqual(same('STALE: x', 'STALE: y'), false, 'another error text');
  assert.strictEqual(same('missing_result_entry', null, { from: long }, { from: 'transport: http 403' }), false, 'unrecognized text against null in to');
  assert.strictEqual(same(long, 'transport: http 403', { from: 'missing_result_entry' }, { from: null }), false, 'unrecognized text against null in from');
  assert.strictEqual(same(dead, 'dead_letter: http 400', { from: long }, { from: 'transport: http 500' }), false, 'the earlier value');
  assert.strictEqual(same(long, 'transport: http 403', { table: 'sync_outbox' }), false, 'another table');
  for (const col of ['retry_count', 'delivered_at', 'payload_json']) {
    assert.strictEqual(same(long, 'transport: http 403', {}, { cols: { [col]: { from: null, to: 1 } } }), false, col);
  }
});

test('a bootstrap may add occurred_at only to an irrigation event, as the UTC instant of its seeded created_at', () => {
  const GO = '2026-11-20T06:00:00.000Z', SEEDED = '2026-11-20 06:00:00', BOOTSTRAP = '/api/v1/sync/edge/bootstrap';
  const uuid = (id, digits = 12) => `irrig-${EUI}-${String(id).padStart(digits, '0')}`;
  const line = (id, created_at, edit) => ({ __rowid: id, id, event_uuid: uuid(id, 15), payload_json: null, created_at, ...edit });
  const event = (id, edit) => ({ event_id: id, event_uuid: uuid(id), action: 'OPEN', ...edit });
  const db = (added = [], changed = []) => (added.length || changed.length ? { irrigation_events: { added, removed: [], changed } } : {});
  // Both sides have the same rows; theirs and ours are the bootstrap bodies.
  const cassette = (seed, body, { path = BOOTSTRAP, method = 'POST', kind = 'sql', between = [], names } = {}) => {
    const steps = [{ id: 'c/seed', kind, cloudHttp: [], db: db(seed) }, ...between,
      { id: (names || 'c') + '/bootstrap', kind: 'timer', db: {}, cloudHttp: [{ method, path, headers: {}, body: { zones: [{ zone_uuid: 'z' }], ...body } }] }];
    return { steps, scenarios: ['c', ...(names ? [names] : [])].map((name) => ({ name, steps: steps.filter((s) => s.id.startsWith(name + '/')).map((s) => ({ id: s.id.slice(name.length + 1) })) })) };
  };
  const run = (seed, theirs, ours, options) => compare(cassette(seed, theirs, options), cassette(seed, ours, options)).pass;
  const one = (created, occurred_at, options) => run([line(1, created)], { irrigationEvents: [event(1)] }, { irrigationEvents: [event(1, { occurred_at })] }, options);

  // The same instant, on both bootstrap routes and in every form that Go reads.
  assert.strictEqual(one(SEEDED, GO), true);
  assert.strictEqual(one(SEEDED, GO, { path: BOOTSTRAP + '/conditional-irrigation-v1' }), true);
  for (const created of ['2026-11-20T06:00:00', '2026-11-20T06:00:00Z', ' 2026-11-20 06:00:00.0004 ', '2026-11-20T08:00:00+02:00', '2026-11-20T01:00:00.000-0500']) assert.strictEqual(one(created, GO), true, created);
  assert.strictEqual(one('2026-11-20 06:00:00.129', '2026-11-20T06:00:00.129Z'), true);
  assert.strictEqual(run([line(1, SEEDED, { payload_json: '{"eventUuid":"own"}' })], { irrigationEvents: [event(1, { event_uuid: 'own' })] }, { irrigationEvents: [event(1, { event_uuid: 'own', occurred_at: GO })] }), true, 'the uuid of the payload');

  // 1 and 2: another instant, among them created_at read as local time.
  for (const at of ['2026-11-20T06:00:01.000Z', '2026-11-20T06:00:00.001Z', '2026-11-21T06:00:00.000Z']) assert.strictEqual(one(SEEDED, at), false, at);
  for (const at of ['2026-11-20T05:00:00.000Z', '2026-11-20T03:00:00.000Z', '2026-11-20T11:00:00.000Z']) assert.strictEqual(one(SEEDED, at), false, 'local time: ' + at);
  // 3: the same instant in another form.
  for (const at of ['2026-11-20T06:00:00Z', '2026-11-20T06:00:00.0Z', '2026-11-20T06:00:00.000000Z', SEEDED, '2026-11-20T06:00:00.000', '2026-11-20T06:00:00.000+00:00', '2026-11-20T07:00:00.000+01:00', Date.parse(GO), null, '']) assert.strictEqual(one(SEEDED, at), false, 'form: ' + at);
  // 4: no readable created_at, another row's, or a time that 0.9 sends too.
  for (const created of [null, undefined, '', 'unknown', 1795413600, '2026-11-20', '2026-11-20 6:00:00', '2026-02-30 06:00:00', '2026-11-20 24:00:00', '2026-11-20T06:00:00+01:60', '2026-11-20T06:00:00+24:00', '9999-12-31T23:59:59-01:00', '2026-11-20 06:00:00 x']) {
    for (const at of [GO, '2026-03-02T06:00:00.000Z', '+010000-01-01T00:59:59.000Z', null]) assert.strictEqual(one(created, at), false, `created_at ${created}, sent ${at}`);
  }
  const OTHER = '2026-11-19T06:00:00.000Z', two = [line(1, SEEDED), line(2, OTHER)], both = (a, b) => ({ irrigationEvents: [event(2, a), event(1, b)] });
  assert.strictEqual(run(two, both(), both({ occurred_at: OTHER }, { occurred_at: GO })), true, 'each event has its own time');
  assert.strictEqual(run(two, both(), both({ occurred_at: GO }, { occurred_at: OTHER })), false, 'times swapped');
  assert.strictEqual(run([line(1, SEEDED), line(2, 'unknown')], both(), both({ occurred_at: GO }, { occurred_at: GO })), false, 'unreadable on one of two');
  assert.strictEqual(run([], { irrigationEvents: [event(1)] }, { irrigationEvents: [event(1, { occurred_at: GO })] }), false, 'no such row');
  assert.strictEqual(run([line(1, SEEDED, { event_uuid: 'x' })], { irrigationEvents: [event(1)] }, { irrigationEvents: [event(1, { occurred_at: GO })] }), false, 'the row has another uuid');
  assert.strictEqual(run([line(1, SEEDED), line(2, OTHER, { event_uuid: 'x' })], both(), both({ event_uuid: uuid(1), occurred_at: GO }, {})), false, 'the uuid of another row');
  const own = { payload_json: '{"event_uuid":"own"}' }, shared = (edit) => ({ irrigationEvents: [event(2, { event_uuid: 'own', ...edit })] });
  assert.strictEqual(run([line(1, SEEDED, own), line(2, OTHER, own)], shared(), shared({ occurred_at: GO })), false, 'the time of another row with the same uuid');
  // As before, two instants in one form are equal once 0.9 sends the field too.
  assert.strictEqual(run([line(1, SEEDED)], { irrigationEvents: [event(1, { occurred_at: GO })] }, { irrigationEvents: [event(1, { occurred_at: GO })] }), true, 'both send it');
  for (const was of [null, undefined, '2026-11-20T06:00:00Z', SEEDED]) assert.strictEqual(run([line(1, SEEDED)], { irrigationEvents: [event(1, { occurred_at: was })] }, { irrigationEvents: [event(1, { occurred_at: GO })] }), false, `0.9 has ${was}`);
  assert.strictEqual(run([line(1, SEEDED)], { irrigationEvents: [event(1, { occurred_at: GO })] }, { irrigationEvents: [event(1)] }), false, 'only 0.9 sends a time');
  // 5: another list, place, route or method.
  const plain = { irrigationEvents: [event(1)] }, timed = event(1, { occurred_at: GO });
  assert.strictEqual(run([line(1, SEEDED)], plain, { ...plain, zones: [{ zone_uuid: 'z', occurred_at: GO }] }), false, 'zones');
  assert.strictEqual(run([line(1, SEEDED)], { ...plain, valve_actuations: [event(1)] }, { ...plain, valve_actuations: [timed] }), false, 'an event in another list');
  assert.strictEqual(run([line(1, SEEDED)], plain, { ...plain, occurred_at: GO }), false, 'the body itself');
  assert.strictEqual(run([line(1, SEEDED)], { x: plain }, { x: { irrigationEvents: [timed] } }), false, 'below the top level');
  assert.strictEqual(run([line(1, SEEDED)], { irrigationEvents: [event(1, { payload: {} })] }, { irrigationEvents: [event(1, { payload: { occurred_at: GO } })] }), false, 'inside the event');
  for (const path of ['/api/v1/sync/edge/events', '/api/v1/sync/edge/history/batches', BOOTSTRAP + '/', BOOTSTRAP + '?x=1', '/x' + BOOTSTRAP]) assert.strictEqual(one(SEEDED, GO, { path }), false, path);
  assert.strictEqual(one(SEEDED, GO, { method: 'PUT' }), false, 'PUT');
  // The rest of the event, its order and its number stay strict.
  assert.strictEqual(run([line(1, SEEDED)], plain, { irrigationEvents: [{ ...timed, action: 'SKIP' }] }), false, 'another field differs');
  assert.strictEqual(run([line(1, SEEDED)], plain, { irrigationEvents: [{ ...timed, created_at: SEEDED }] }), false, 'another field is added');
  assert.strictEqual(run(two, both(), { irrigationEvents: [event(1, { occurred_at: GO }), event(2, { occurred_at: OTHER })] }), false, 'order');
  assert.strictEqual(run(two, plain, { irrigationEvents: [timed, event(2, { occurred_at: OTHER })] }), false, 'an event more');
  // Only the scenario's SQL seeds: not a row or a created_at the backend wrote.
  const between = (kind, to) => [{ id: 'c/between', kind, cloudHttp: [], db: db([], [{ __rowid: 1, cols: { created_at: { from: SEEDED, to } } }]) }];
  assert.strictEqual(one(SEEDED, GO, { kind: 'timer' }), false, 'a row the backend wrote');
  assert.strictEqual(one(SEEDED, OTHER, { between: between('timer', OTHER) }), false, 'a created_at the backend wrote');
  assert.strictEqual(one(SEEDED, OTHER, { between: between('sql', OTHER) }), true, 'a created_at the scenario changed');
  assert.strictEqual(one(SEEDED, GO, { between: between('sql', OTHER) }), false, 'the earlier created_at');
  assert.strictEqual(one(SEEDED, GO, { names: 'd' }), false, 'a row of the scenario before');
  // The identity must be the seed's too: any backend change to the row ends the exception.
  const edited = (kind, col, from, to) => ({ between: [{ id: 'c/between', kind, cloudHttp: [], db: db([], [{ __rowid: 1, cols: { [col]: { from, to } } }]) }] });
  const as = (id, edit) => ({ irrigationEvents: [event(1, { event_uuid: id, ...edit })] }), A = '{"event_uuid":"A"}', B = '{"event_uuid":"B"}';
  for (const [kind, pass] of [['sql', true], ['timer', false]]) {
    assert.strictEqual(run([line(1, SEEDED, { payload_json: A })], as('B'), as('B', { occurred_at: GO }), edited(kind, 'payload_json', A, B)), pass, 'payload_json uuid: ' + kind);
    assert.strictEqual(run([line(1, SEEDED, { event_uuid: 'A' })], as('B'), as('B', { occurred_at: GO }), edited(kind, 'event_uuid', 'A', 'B')), pass, 'event_uuid column: ' + kind);
    assert.strictEqual(one(SEEDED, GO, edited(kind, 'action', 'OPEN', 'SKIP')), pass, 'another column: ' + kind);
  }
  // An identity that is missing or unusable in the row and in both events proves nothing.
  const bare = (edit) => { const { event_uuid, ...rest } = event(1, edit); return { irrigationEvents: [rest] }; };
  for (const none of [null, undefined]) assert.strictEqual(run([line(1, SEEDED, { event_uuid: none })], bare(), bare({ occurred_at: GO })), false, `no uuid anywhere, row has ${none}`);
  for (const [col, id] of [['""', ''], ['7', 7]]) assert.strictEqual(run([line(1, SEEDED, { payload_json: `{"event_uuid":${col}}` })], as(id), as(id, { occurred_at: GO })), false, 'unusable uuid ' + col);
  const noId = (edit) => { const { event_id, ...rest } = event(1, edit); return { irrigationEvents: [rest] }; };
  assert.strictEqual(run([line(1, SEEDED, { id: undefined })], noId(), noId({ occurred_at: GO })), false, 'no event_id anywhere');
});
