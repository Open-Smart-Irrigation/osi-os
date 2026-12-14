'use strict';
const { farm } = require('./farm');

// SX126x explicit header, 8-symbol preamble, 125 kHz, CR 4/5, no FOpts.
// MHDR + minimum FHDR + FPort + MIC = 13 bytes. Output in milliseconds.
function airtime(bytes, sf, up = false) {
  if (!Number.isInteger(bytes) || bytes < 1 || bytes > 51 || !Number.isInteger(sf) || sf < 7 || sf > 12)
    throw RangeError('outside bench envelope');
  const bits = 8 * (bytes + 13) - 4 * sf + 28 + (up ? 16 : 0);
  const blocks = Math.ceil(bits / (4 * (sf >= 11 ? sf - 2 : sf)));
  return ((20.25 + 5 * blocks) * 2 ** sf * 8) / 1000;
}

// Class A with one response opportunity per uplink. A late application
// misses both windows here. No queued reply is carried to another request.
function trial({ sf, up, down, loss = 0, late = 0, seed = 17, trials = 1000, attempts = 3 }) {
  function random() {
    seed = (Math.imul(1664525, seed) + 1013904223) >>> 0;
    return seed / 4294967296;
  }
  let uplinks = 0,
    received = 0,
    downlinks = 0,
    lateReplies = 0,
    completed = 0,
    unknown = 0;
  for (let i = 0; i < trials; i++) {
    const before = received,
      done = completed;
    for (let j = 0; j < attempts; j++) {
      uplinks++;
      if (random() < loss) continue;
      received++;
      if (random() < late) {
        lateReplies++;
        continue;
      }
      downlinks++;
      if (random() < loss) continue;
      completed++;
      break;
    }
    if (before !== received && completed === done) unknown++;
  }
  return {
    trials,
    uplinks,
    received,
    lateReplies,
    downlinks,
    completed,
    unknown,
    upMs: Math.round(uplinks * airtime(up, sf, true)),
    downMs: Math.round(downlinks * airtime(down, sf)),
  };
}

async function measure(size) {
  const f = await farm(size);
  try {
    const pages = [],
      details = [];
    for (let i = 0; i < size; i++) {
      if (i % 8 === 0) pages.push((await f.exchange([1, 0, 0, i / 8])).length);
      details.push((await f.exchange([2, 0, 0, i])).length);
    }
    // Repeat the first page, then change only the first plot’s schedule flag.
    await f.exchange([1, 1, 0, 0]);
    const unchanged = await f.exchange([1, 2, 0, 0, 1, 0]);
    const create = Buffer.from([4, 3, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 10, 0]);
    create.writeUInt32LE(f.start, 6);
    create.writeUInt32LE(f.start + 30, 10);
    if ((await f.exchange(create))[8] !== 0) throw Error('fixture schedule failed');
    const changed = await f.exchange([1, 4, 0, 0, 2, 0]);
    return [7, 10, 12].map((sf) => {
      const total = (frames) => Math.round(frames.reduce((sum, n) => sum + airtime(n, sf), 0));
      return {
        size,
        sf,
        pages: pages.length,
        downBytes: pages.reduce((a, b) => a + b, 0),
        upMs: Math.round(pages.length * airtime(4, sf, true)),
        downMs: total(pages),
        detailOnlyDownMs: total(details),
        refreshUpMs: airtime(6, sf, true),
        unchangedBytes: unchanged.length,
        unchangedDownMs: airtime(unchanged.length, sf),
        oneChangeBytes: changed.length,
        oneChangeDownMs: airtime(changed.length, sf),
      };
    });
  } finally {
    f.cleanup();
  }
}

async function main() {
  const farms = [];
  for (const n of [1, 5, 8, 10, 25, 50]) farms.push(...(await measure(n)));
  const losses = [];
  for (const loss of [0, 0.1, 0.3, 0.5])
    for (const late of [0, 0.1]) {
      losses.push({ loss, late, ...trial({ sf: 12, up: 16, down: 9, loss, late }) });
    }
  console.log(JSON.stringify({ farms, losses }, null, 2));
}
module.exports = { airtime, measure, trial };
if (require.main === module)
  main().catch((e) => {
    console.error(e);
    process.exitCode = 1;
  });
