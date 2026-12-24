'use strict';

// F-TZ-1 (osi-daily-scheduler/index.js:186-190, :284): inject node
// 4b7b6d3b8d1f0d31 carries a dailyTick boot-arming marker that suppresses zone
// evaluation when fired through receive(). Real 06:00 fires call
// injectNode.send({ payload: null }) directly without dailyTick.
const DAILY_SCHEDULE_INJECT_ID = '4b7b6d3b8d1f0d31';

const MEAN_QUERY_NODE = 'd0b2b1c1a937e16d';
const DECIDE_NODE = '5f0d2b7e9b9b1b3a';
const INSERT_EVENT_NODE = '2cb3b5c1a3d0e5f7';
const DAILY_NODES = new Set([
  'a0a61f4b7dca1c2e', // build zones query
  'd7ad7b3d0c9e0b8a', // DB: schedules/zones
  MEAN_QUERY_NODE,
  'f4f8af0d3a4f3e5c', // DB: mean last hour
  DECIDE_NODE,
  INSERT_EVENT_NODE,
  '3a0d9d0f1a1b2c3d', // DB: update last_triggered_at
]);

// Daily steps on which 0.9 evaluates a zone, fails, and so leaves no DB,
// radio, MQTT or cloud effect. Each names the node that must have failed and
// the exact error it must have raised during that same step.
const NOT_PRIMITIVE = { node: DECIDE_NODE, error: 'TypeError: Cannot convert object to primitive value' };
const NAN_COLUMN = { node: INSERT_EVENT_NODE, error: 'Error: SQLITE_ERROR: no such column: NaN' };
// Number(zone_id) rounds past 2^53, so the INSERT names a zone that is absent.
const ROUNDED_ZONE = { node: INSERT_EVENT_NODE, error: 'Error: SQLITE_CONSTRAINT: FOREIGN KEY constraint failed' };
const EXPECTED_NO_EFFECT = new Map([
  ['daily-dendro-noncoercible-reasoning/daily-tick-with-malformed-reasoning', NOT_PRIMITIVE],
  ['daily-dendro-received-local-fallback/daily-tick-with-malformed-shared-received-at', NOT_PRIMITIVE],
  ['daily-dendro-noncoercible-dates/tick-with-computed', NOT_PRIMITIVE],
  ['daily-dendro-noncoercible-dates/tick-with-received', NOT_PRIMITIVE],
  ['daily-data-edges/non-numeric-threshold', NAN_COLUMN],
  ['prior-daily-mean-stable/non-numeric-threshold', NAN_COLUMN],
  ['daily-large-zone-id/tick', ROUNDED_ZONE],
  ['daily-mid-zone-id/tick', ROUNDED_ZONE],
]);

function injectNodeRedTimer(h, id, msg) {
  if (id === DAILY_SCHEDULE_INJECT_ID) {
    const node = h.RED.nodes.getNode(id);
    if (!node) throw new Error('missing node ' + id);
    node.send({ payload: null });
    return;
  }
  h.inject(id, msg || { payload: Date.now() });
}

// Watches the oracle's daily-scheduler nodes while run() fires one 06:00 step
// and settles. It reads messages and never changes them. Errors come from
// state.caught (release-smoke observation.js): the scheduler tab has catch
// nodes, so Node-RED does not log these errors and cassette.errors lacks them.
//   zonesQueried    zones split out of the schedules query
//   zonesEvaluated  zones delivered to the decide node, with their ids
function dailyObserver(h) {
  let seen = null;
  h.RED.hooks.add('onReceive.dailyGuard', (event) => {
    if (!seen) return;
    const id = event.destination?.node?.id;
    if (id === MEAN_QUERY_NODE && event.msg?.payload?.zone_id != null) seen.zonesQueried++;
    if (id === DECIDE_NODE && event.msg?.zone?.zone_id != null) {
      seen.zonesEvaluated++;
      seen.zoneIds.push(String(event.msg.zone.zone_id));
    }
  });
  return async function observe(run) {
    const from = h.state.caught.length;
    seen = { zonesQueried: 0, zonesEvaluated: 0, zoneIds: [], errors: [] };
    const result = seen;
    try { await run(); } finally { seen = null; }
    for (const { sourceId: node, message } of h.state.caught.slice(from)) {
      if (!DAILY_NODES.has(node)) continue;
      // Two catch nodes can receive the same error.
      if (result.errors.some((e) => e.node === node && e.message === String(message))) continue;
      result.errors.push({ node, message: String(message) });
    }
    return result;
  };
}

function stepHasEffect(st) {
  return Object.keys(st.db || {}).length > 0
    || (st.radio || []).length > 0
    || (st.mqtt || []).length > 0
    || (st.cloud || []).length > 0;
}

function dailyStepProblem(st) {
  if (stepHasEffect(st)) return null;
  const none = 'recorded no DB, radio, MQTT or cloud effect on 0.9';
  const want = EXPECTED_NO_EFFECT.get(st.id);
  if (!want) return none + ' and is not an expected no-effect step';
  const seen = st.dailyEval;
  if (!seen) return none + ' and carries no dailyEval evidence';
  if (!(seen.zonesEvaluated >= 1)) return none + ' and 0.9 evaluated no zone';
  if (!(seen.errors || []).some((e) => e.node === want.node && e.message === want.error)) {
    return none + ' and node ' + want.node + ' did not fail with ' + want.error + '; errors: ' + JSON.stringify(seen.errors || []);
  }
  return null;
}

// Guard against a silent or suppressed 0.9 daily-schedule-0600 recording,
// which would compare nothing against 0.9. Every daily step is judged alone:
// neither another step's effect nor cassette.errors excuses it.
function checkDailyScheduleRecording(cassette) {
  const problems = (cassette?.steps || [])
    .filter((st) => st.kind === 'timer' && st.request?.timer === 'daily-schedule-0600')
    .map((st) => [st.id, dailyStepProblem(st)])
    .filter(([, problem]) => problem);
  if (!problems.length) return { ok: true };
  return { ok: false, reason: problems.map(([id, problem]) => 'daily-schedule-0600 step ' + id + ' ' + problem).join('\n') };
}

module.exports = {
  DAILY_SCHEDULE_INJECT_ID,
  EXPECTED_NO_EFFECT,
  injectNodeRedTimer,
  dailyObserver,
  checkDailyScheduleRecording,
};
