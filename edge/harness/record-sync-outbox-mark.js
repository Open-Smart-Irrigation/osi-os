'use strict';

// Re-record from the pinned function and real rejection policy. No backend,
// network or SQLite instance is started. Run with Node 20.18.3 and --check to verify.
const assert = require('node:assert/strict');
const { execFileSync } = require('node:child_process');
const { createHash } = require('node:crypto');
const fs = require('node:fs');
const Module = require('node:module');
const path = require('node:path');
const vm = require('node:vm');

const oracle = '7f6fd15b9257faf396e1a50ef006e90b20a284d3';
const root = path.resolve(__dirname, '..', '..');
const share = 'conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share';
const helper = share + '/node-red/osi-rejection-recovery/index.js';
const output = path.join(root, 'edge/go/internal/syncoutbox/testdata/mark.json');
const markAt = '2026-11-30T12:00:00.000Z';
const failAt = '2026-11-30T12:00:03.017Z';
const oldAt = '2026-11-30T11:45:00.000Z';

function fromOracle(file) {
  return execFileSync('git', ['show', oracle + ':' + file], { cwd: root, encoding: 'utf8', maxBuffer: 32 << 20 });
}

const body = JSON.parse(fromOracle(share + '/flows.json')).find(node => node.id === 'sync-outbox-mark').func;
const policySource = fromOracle(helper);
const policy = new Module(helper);
policy._compile(policySource, helper);
const runNode = new vm.Script('(function () {\n' + body + '\n})()', { filename: 'sync-outbox-mark.js' });
const sha256 = value => createHash('sha256').update(value).digest('hex');

const outboxError = { source: 'outbox', message: 'previous outbox error', at: oldAt };
const pollError = { source: 'poll', message: 'previous poll error', at: oldAt };
const result = (eventUuid, status, extra) => ({ eventUuid, status, ...extra });
const rejection = (eventUuid, rejectionCode, rejectionClass, reason) =>
  result(eventUuid, 'REJECTED', { rejectionCode, rejectionClass, reason });
const applied = result('a', ' applied ');
const duplicate = { event_uuid: ' b\uFEFF', status: ' duplicate\t' };
const permanent = rejection('b', 'invalid_payload', 'permanent', "bad farmer's record");
const repairable = result('c', 'REJECTED', {
  rejection_code: ' ownership_precondition_missing ', rejection_class: 'repairable', message: 'claim missing',
});
const retry = result('d', 'retryable_error');

function scenario(name, ids, results, options = {}) {
  const { statusCode = 200, payload = { results }, ...controls } = options;
  return { name, msg: { statusCode, _syncEventIds: ids, payload }, ...controls };
}

const cases = [
  scenario('applied and duplicate clear outbox error', ['a', 'b'], [duplicate, applied]),
  scenario('terminal rejected only keeps error and old freshness', ['b', 'c'], [repairable, permanent]),
  scenario('rejection summary counts and ties retain request order', ['c', 'b', 'a', 'f', 'd', 'e', 'g', 'h'], [
    rejection('a', 'unknown_op', 'PERMANENT', 'same'), permanent, repairable,
    rejection('d', 'missing_event_uuid', 'PERMANENT', ''),
    rejection('e', 'ownership_mismatch', 'PERMANENT', 'same'),
    rejection('f', 'integrity_violation', 'PERMANENT', 'fifth'),
    rejection('g', 'equal_version_payload_conflict', 'PERMANENT', 'equal'),
    rejection('h', 'irrigation_event_identity_collision', 'PERMANENT', 'collision'),
  ]),
  scenario('retry only clears prior outbox error without freshness', ['d'], [retry]),
  scenario('mixed marks run delivered then per rejection then retry', ['b', 'a', 'd', 'c'], [retry, repairable, permanent, applied], { statusCode: 207 }),
  scenario('protocol issues take precedence over rejection summary', ['a', 'b', 'c'], [applied, permanent]),
  scenario('poll error survives clean completion', ['a'], [applied], { prior: pollError }),
  scenario('no prior error stays absent', ['a'], [applied], { prior: null }),
  scenario('an intervening poll error survives completion', ['a'], [applied], { priorDuringMarks: pollError }),
  scenario('missing results counts each requested ID', ['a', 'b'], null, { payload: '{"results":[]}' }),
  scenario('eventResults alias and numeric IDs', [42], null, { payload: { results: false, eventResults: [result(null, 'APPLIED', { event_uuid: 42 })] } }),
  scenario('empty results takes precedence over alias', ['a'], [], { payload: { results: [], eventResults: [applied] } }),
  scenario('malformed and repeated unrequested rows', ['a', 'b', 'c', 'd'], [
    null, 42, [], result('unexpected', 'APPLIED'), result('unexpected', 'DUPLICATE'),
    applied, applied, result('b', 'mystery'), result('c', ''),
  ]),
  scenario('untyped and nonterminal rejections retry with protocol errors', ['a', 'b', 'c', 'd'], [
    result('a', 'REJECTED'), rejection('b', 'parent_missing', 'RETRYABLE', 'missing parent'),
    rejection('c', 'invalid_payload', 'REPAIRABLE'), rejection('d', 'typo', 'PERMANENT'),
  ]),
  scenario('missing helper refuses terminal rejection', ['b'], [permanent], { rejectionPolicy: false }),
  scenario('unrequested diagnostic limited to 500 UTF-16 units', ['a'], [
    result('x'.repeat(462) + '🌧z', 'APPLIED'), applied,
  ]),
  scenario('rejection diagnostic limited to 500 UTF-16 units', ['a'], [
    rejection('a', 'stale_sync_version', 'PERMANENT', 'x'.repeat(469) + '🌧z'),
  ]),
  scenario('HTTP failure updates only error without IDs', [], null, { statusCode: 503, prior: pollError }),
  scenario('status string is not HTTP success', ['a'], [applied], { statusCode: '200' }),
  scenario('fractional status leaves statusCode null', ['a'], [applied], { statusCode: 200.5 }),
  scenario('null status leaves statusCode null', ['a'], [applied], { statusCode: null }),
  { name: 'missing status leaves statusCode null', msg: { _syncEventIds: ['a'], payload: { results: [applied] } } },
  scenario('HTTP success without request IDs leaves state untouched', undefined, [applied]),
  scenario('HTTP success with empty request IDs leaves state untouched', [], [applied], { statusCode: 299 }),
  scenario('duplicate requested IDs throw before any mark or patch', ['a', 'a'], [applied]),
  scenario('duplicate errors check delivered before retryable group', ['a', 'b', 'b', 'a'], [applied, result('b', 'RETRYABLE_ERROR')]),
  scenario('duplicate errors name the first repeat within a group', ['a', 'b', 'b', 'a'], [applied, duplicate]),
  scenario('result status coercion throws before marks', ['a'], [result('a', { toString: null })]),
  scenario('IDs are not trimmed on the request side', [' a', 'a'], [applied]),
  scenario('distinct UTF-16 IDs remain distinct', ['\uD800', '\uD801'], [result('\uD801', 'DUPLICATE'), result('\uD800', 'APPLIED')]),
  scenario('coercion error throws before marks', [{ toString: null }], [applied]),
  scenario('stale guarded response updates only error', ['a'], [applied], { peerAccepted: false }),
  scenario('empty mark error uses the Error fallback', ['a'], [applied], { failMark: 1, markError: '' }),
  scenario('failed first SQL mark updates only error', ['a', 'b', 'd'], [applied, permanent, retry], { failMark: 1 }),
  scenario('failed retry mark updates only error after successful prefix', ['a', 'b', 'd'], [applied, permanent, retry], { failMark: 3 }),
];

function readMark(sql) {
  const quoted = /'((?:''|[^'])*)'/g;
  const fields = Array.from(sql.matchAll(quoted), match => match[1].replace(/''/g, "'"));
  const [at, ...rest] = fields;
  if (sql.startsWith('UPDATE sync_outbox SET delivered_at = ')) return { kind: 'delivered', at, ids: rest };
  if (sql.startsWith('UPDATE sync_outbox SET rejected_at = ')) {
    const [reason, code, rejectionClass, id] = rest;
    return { kind: 'rejected', at, ids: [id], reason, code, rejectionClass };
  }
  assert(sql.startsWith('UPDATE sync_outbox SET retry_count = retry_count + 1, '), sql);
  return { kind: 'retry', at, ids: rest };
}

async function capture(fixture, control) {
  const { msg, prior = outboxError, rejectionPolicy = true } = fixture;
  const { failMark, peerAccepted, priorDuringMarks, markError = 'synthetic SQLite mark failure' } = control;
  const patches = [];
  const marks = [];
  const callbacks = [];
  let currentClock = markAt;
  const flowState = new Map([['sync_state', {
    lastOutboxBatchCount: 70, lastOutboxRetryableCount: 71, lastOutboxRejectedCount: 72,
    lastOutboxProtocolErrorCount: 73, lastOutboxDeliverySuccessAt: oldAt,
    updatedAt: oldAt, ...(prior === null ? {} : { lastError: prior }),
  }]]);
  const context = {
    msg: { ...msg, ...(peerAccepted === false ? { _syncConditionalRequestId: 'synthetic-request' } : {}) },
    Date: class extends Date {
      constructor() { super(currentClock); }
      static now() { return new Date(currentClock).valueOf(); }
    },
    Object: { assign(target, current, patch) {
      patches.push(patch);
      return Object.assign(target, current, patch);
    } },
    flow: { get: key => flowState.get(key), set: (key, value) => flowState.set(key, value) },
    node: { warn() {} },
    osiLib: { require(name) {
      if (name === 'rejection-recovery') return { ok: rejectionPolicy, value: policy.exports };
      assert.equal(name, 'osi-irrigation-policy');
      return { ok: true, value: {
        flowPeerDb: () => ({}),
        acceptPeerCapabilities: async () => ({ accepted: peerAccepted }),
      } };
    } },
    osiDb: { Database: class {
      run(sql, callback) {
        assert.equal(patches.length, 0, 'state patched before durable mark callback');
        marks.push(readMark(sql));
        callbacks.push(() => {
          assert.equal(patches.length, 0, 'state patched while durable mark was pending');
          currentClock = failAt;
          if (priorDuringMarks) flowState.get('sync_state').lastError = priorDuringMarks;
          if (marks.length === failMark) {
            callback(new Error(markError));
          } else {
            callback(null);
          }
        });
      }
      close(callback) { callback(null); }
    } },
  };

  let error = null;
  let settled = false;
  const done = runNode.runInNewContext(context).catch(err => { error = err.message; }).finally(() => { settled = true; });
  while (!settled) {
    await new Promise(resolve => setImmediate(resolve));
    assert(settled || callbacks.length > 0, 'function stalled without a pending mark');
    for (const callback of callbacks.splice(0)) callback();
  }
  await done;
  return { marks, patches, error };
}

(async () => {
  for (const fixture of cases) {
    fixture.expected = await capture(fixture, fixture);
    if (fixture.failMark || fixture.peerAccepted === false) fixture.completed = await capture(fixture, {});
  }
  const receipt = JSON.stringify({
    oracle, functionSha256: sha256(body), policySha256: sha256(policySource),
    markAt, failAt, outboxError, cases,
  }, null, 2) + '\n';
  if (process.argv[2] === '--check') assert.equal(fs.readFileSync(output, 'utf8'), receipt);
  else fs.writeFileSync(output, receipt);
  console.log('sync-outbox-mark pinned function vectors:', cases.length);
})().catch(error => { console.error(error); process.exitCode = 1; });
