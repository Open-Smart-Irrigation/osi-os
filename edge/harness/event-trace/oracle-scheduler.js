'use strict';

const fs = require('node:fs');
const path = require('node:path');
const { internalBinding } = require('internal/test/binding');
const { setClock, clockNow } = require('./clock');

// The pinned Node's timer lists and processTimers still choose callback order.
// Only libuv's clock and wake-up signal are supplied by the fixture.
function oracleScheduler(run, clock, record) {
  const binding = internalBinding('timers');
  const getNativeNow = binding.getLibuvNow;
  const scheduleNative = binding.scheduleTimer;
  const toggleNative = binding.toggleTimerRef;
  let base, boot, mono = 0, next = Infinity;

  binding.getLibuvNow = () => base === undefined ? getNativeNow() : base + mono;
  binding.scheduleTimer = delay => {
    if (base === undefined) scheduleNative(delay);
    else next = Math.min(next, mono + delay);
  };
  binding.toggleTimerRef = ref => { if (base === undefined) toggleNative(ref); };
  const { processTimers } = require('internal/timers').getTimerCallbacks(process._tickCallback);

  function timersPhase() {
    next = Infinity;
    const expiry = processTimers(base + mono);
    if (expiry) next = Math.min(next, Math.abs(expiry) - base);
  }

  function start() {
    base = getNativeNow();
    boot = clockNow(clock);
    // Supersede any wake armed while Node-RED and its modules were loading.
    scheduleNative(2 ** 31 - 1);
    toggleNative(false);
    timersPhase();
    record('scheduler-boot', new Date(boot).toISOString(), { virtualMonoMs: mono, nativeBaseMs: base });
    const command = path.join(run, 'advance-request');
    const receipt = path.join(run, 'advance-complete');
    const acknowledge = data => {
      fs.writeFileSync(receipt + '.new', JSON.stringify(data));
      fs.renameSync(receipt + '.new', receipt);
    };
    let running = false;
    fs.watch(run, async (_, name) => {
      if (name !== 'advance-request' || running || !fs.existsSync(command)) return;
      running = true;
      let target;
      try {
        target = Number(fs.readFileSync(command, 'utf8'));
        if (!Number.isSafeInteger(target) || target < mono || target > 90000) throw new Error('invalid timer advance');
        let phases = 0;
        while (next <= target) {
          if (++phases > 2000 || next < mono) throw new Error('invalid native timer phase');
          mono = next;
          setClock(clock, boot + mono);
          timersPhase();
          await new Promise(resolve => setImmediate(resolve));
        }
        mono = target;
        setClock(clock, boot + mono);
        record('scheduler-advanced', String(target), { virtualMonoMs: mono, next: Number.isFinite(next) ? next : null });
        acknowledge({ target });
      } catch (error) {
        acknowledge({ target, error: error.stack });
      } finally {
        running = false;
      }
    });
  }

  return { start, mono: () => mono };
}

module.exports = { oracleScheduler };
