'use strict';
const { airtime } = require('./simulate');

// Explicit stress case, not a regional channel planner. One sub-band each
// for watch and gateway, RX1 only, both senders pace airtime independently.
// No MAC traffic and no background users unless the caller delays a reply.
function channel({ sf, fraction = 0.01, rxMs = 1000, coordinate = false }) {
  let watchReady = 0,
    gatewayReady = 0,
    heardReady = 0,
    elapsed = 0;
  return function slot(up, down, { miss = false, late = false, drop = false, editMs = 0 } = {}) {
    const upTime = airtime(up, sf, true);
    // Infer cooldown only from a downlink the watch actually heard. Keep a
    // millisecond guard for rounding at the simulated RX1 boundary.
    const earliest = coordinate ? heardReady + 1 - rxMs - upTime : 0;
    const tx = Math.max(elapsed + editMs, watchReady, earliest);
    const delivered = tx + upTime;
    watchReady = tx + upTime / fraction;
    const rx = delivered + rxMs;
    const status = miss
      ? 'lost uplink'
      : late
        ? 'too late'
        : rx < gatewayReady
          ? 'busy'
          : drop
            ? 'lost reply'
            : 'received';
    if (status === 'received' || status === 'lost reply') {
      const downTime = airtime(down, sf);
      gatewayReady = rx + downTime / fraction;
      if (status === 'received') heardReady = gatewayReady;
      elapsed = rx + downTime;
    } else elapsed = delivered + rxMs + 1000;
    return { tx, delivered, rx, elapsed, status };
  };
}

function timing(sf) {
  const slot = channel({ sf });
  const detail = slot(4, 20);
  const attempts = [slot(16, 9, { miss: true }), slot(16, 9, { miss: true }), slot(16, 9)];
  return { sf, detail, attempts, ageSeconds: (attempts[2].delivered - detail.delivered) / 1000 };
}
// Condition on a successful detail read. The first delivered create fixes
// the outcome, even if RX1 is busy or the reply is lost. Later attempts
// ask for the same receipt. phaseMs is the detail's offset into a UTC minute.
function schedule({ sf, coordinate, detailBytes = 20, faults = [], phaseMs = 0, editMs = 0 }) {
  const slot = channel({ sf, coordinate });
  const detail = slot(4, detailBytes);
  const attempts = [];
  let saved,
    outcome = 'unreached';
  for (let i = 0; i < 3; i++) {
    const a = slot(16, 9, { ...faults[i], editMs: i === 0 ? editMs : 0 });
    a.ageMinutes = Math.floor((phaseMs + a.delivered - detail.delivered) / 60000);
    attempts.push(a);
    if (a.status === 'lost uplink') continue;
    if (saved === undefined) saved = a.ageMinutes <= 5;
    const received = a.status === 'received';
    outcome = saved
      ? received
        ? 'confirmed'
        : 'savedUnknown'
      : received
        ? 'expired'
        : 'expiredUnknown';
    if (received) break;
  }
  return {
    sf,
    coordinate,
    detailBytes,
    outcome,
    attempts,
    elapsed: attempts.at(-1).elapsed - detail.elapsed,
    upMs: attempts.length * airtime(16, sf, true),
  };
}

// Use identical per-attempt losses and minute offsets for each pair.
function sweep(sf, loss, detailBytes = 20) {
  const trials = 1000,
    editMs = 15000,
    late = 0.1;
  let seed = 17;
  const random = () => (seed = (Math.imul(1664525, seed) + 1013904223) >>> 0) / 4294967296;
  const rows = [false, true].map((coordinate) => ({
    sf,
    loss,
    late,
    editMs,
    trials,
    coordinate,
    detailBytes,
    confirmed: 0,
    savedUnknown: 0,
    expired: 0,
    expiredUnknown: 0,
    unreached: 0,
    busy: 0,
    uplinks: 0,
    downlinks: 0,
  }));
  for (let i = 0; i < trials; i++) {
    const phaseMs = Math.floor(random() * 60000);
    const faults = Array.from({ length: 3 }, () => ({
      miss: random() < loss,
      drop: random() < loss,
      late: random() < late,
    }));
    for (const row of rows) {
      const run = schedule({ sf, detailBytes, coordinate: row.coordinate, phaseMs, editMs, faults });
      row[run.outcome]++;
      row.uplinks += run.attempts.length;
      for (const a of run.attempts) {
        if (a.status === 'busy') row.busy++;
        if (['received', 'lost reply'].includes(a.status)) row.downlinks++;
      }
    }
  }
  return rows;
}
module.exports = { channel, timing, schedule, sweep };
if (require.main === module) {
  const rates = [7, 10, 12];
  const report = {
    twoMisses: rates.map(timing),
    noLoss: rates.flatMap((sf) => [false, true].map((coordinate) => schedule({ sf, coordinate }))),
    paired: rates.flatMap((sf) =>
      [0, 0.1, 0.3, 0.5].flatMap((loss) => [20, 14].flatMap((bytes) => sweep(sf, loss, bytes))),
    ),
  };
  console.log(JSON.stringify(report, null, 2));
}
