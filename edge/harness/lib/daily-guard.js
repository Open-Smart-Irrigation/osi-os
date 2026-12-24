'use strict';

// F-TZ-1 (osi-daily-scheduler/index.js:186-190, :284): inject node
// 4b7b6d3b8d1f0d31 carries a dailyTick boot-arming marker that suppresses zone
// evaluation when fired through receive(). Real 06:00 fires call
// injectNode.send({ payload: null }) directly without dailyTick.
const DAILY_SCHEDULE_INJECT_ID = '4b7b6d3b8d1f0d31';

function injectNodeRedTimer(h, id, msg) {
  if (id === DAILY_SCHEDULE_INJECT_ID) {
    const node = h.RED.nodes.getNode(id);
    if (!node) throw new Error('missing node ' + id);
    node.send({ payload: null });
    return;
  }
  h.inject(id, msg || { payload: Date.now() });
}

function stepHasEffect(st) {
  return Object.keys(st.db || {}).length > 0
    || (st.radio || []).length > 0
    || (st.mqtt || []).length > 0
    || (st.cloud || []).length > 0;
}

// Guard against a silent/suppressed 0.9 daily-schedule-0600 recording: if a
// scenario invokes daily-schedule-0600 and 0.9 recorded no DB, radio, MQTT,
// cloud, or runtime error effect at all, the 06:00 evaluation was suppressed
// and compared nothing against 0.9.
function checkDailyScheduleRecording(cassette) {
  const dailySteps = (cassette?.steps || []).filter(
    (st) => st.kind === 'timer' && st.request?.timer === 'daily-schedule-0600',
  );
  if (!dailySteps.length) return { ok: true };
  if (dailySteps.some(stepHasEffect)) return { ok: true };
  if ((cassette?.errors || []).length > 0) return { ok: true };
  return {
    ok: false,
    reason: 'daily-schedule-0600 recorded no DB, radio, MQTT, cloud, or error effect on 0.9',
  };
}

module.exports = {
  DAILY_SCHEDULE_INJECT_ID,
  injectNodeRedTimer,
  checkDailyScheduleRecording,
};
