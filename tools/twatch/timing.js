'use strict';
const { airtime } = require('./simulate');

// Explicit stress case, not a regional channel planner. One sub-band each
// for watch and gateway, RX1 only, both senders pace airtime independently.
// No MAC traffic and no background users unless the caller delays a reply.
function channel({ sf, fraction = 0.01, rxMs = 1000 }) {
  let watchReady = 0,
    gatewayReady = 0,
    elapsed = 0;
  return function slot(up, down, { miss = false, late = false, drop = false } = {}) {
    const tx = Math.max(elapsed, watchReady);
    const upTime = airtime(up, sf, true);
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
module.exports = { channel, timing };
if (require.main === module) console.log(JSON.stringify([7, 10, 12].map(timing), null, 2));
