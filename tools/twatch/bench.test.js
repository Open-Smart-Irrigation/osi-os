'use strict';
const test = require('node:test');
const assert = require('node:assert/strict');
const { farm } = require('./farm');
const { airtime } = require('./simulate');

test('8 zones in a single reply and a partial final page', async (t) => {
  const f = await farm(10);
  t.after(f.cleanup);
  const a = await f.exchange(Buffer.from([1, 1, 0, 0]));
  assert.equal(a.length, 24);
  assert.equal(a[8], 18);
  assert.equal(a[22], 255);
  assert.equal((await f.exchange(Buffer.from([1, 2, 0, 1]))).length, 12);
});

test('SF12 24 application bytes down, CRC only on uplink', () => {
  assert.equal(airtime(24, 12), 1810.432);
  assert.equal(airtime(24, 12, true), 1974.272);
});

const { watch } = require('./console');
const { kPa } = require('./farm');
const { trial, measure } = require('./simulate');

async function bench(t, size = 8) {
  const f = await farm(size);
  const w = watch();
  t.after(() => {
    w.close();
    f.cleanup();
  });
  async function tap(key) {
    const s = await w.action(key);
    return s.bytes.length ? w.action(await f.exchange(s.bytes)) : s;
  }
  return { f, w, tap };
}

test('native watch decodes pages, exact depths, missing and stale values, 28 history bins', async (t) => {
  const { tap } = await bench(t, 10);
  const first = await tap(0);
  assert.match(first.text, /06   23 kPa  old/);
  assert.match(first.text, /08   -- kPa/);
  assert.match((await tap(2)).text, /09 /);
  await tap(0);
  assert.match((await tap(1)).text, /Plot 10/);
  const history = await tap(1);
  assert.equal(history.text.trim().split('\n').length, 9);
  assert.match(history.text, /--/);
  await tap(0);
  await tap(0);
  await tap(2);
  assert.match((await tap(1)).text, /15 cm   18\n30 cm   10\n60 cm   5/);
});

test('lost request and lost receipt, duplicate and racing retries, then two scheduler ticks', async (t) => {
  const { f, w, tap } = await bench(t);
  await tap(0);
  await tap(1);
  await tap(2);
  await tap(2);
  const pending = await w.action(3);
  assert.equal(pending.bytes.length, 16);
  assert.match(pending.text, /unconfirmed/);
  assert.equal(f.snapshot(0).revision, 0);
  const retry = await w.action(0);
  assert.deepEqual(retry.bytes, pending.bytes);
  const [lost, again] = await Promise.all([f.exchange(pending.bytes), f.exchange(retry.bytes)]);
  assert.deepEqual(again, lost);
  assert.equal(lost.length, 9);
  assert.equal(f.snapshot(0).revision, 1);
  const collision = Buffer.from(pending.bytes);
  collision[14]++;
  assert.equal((await f.exchange(collision))[8], 3);
  const receipt = await tap(0);
  assert.match(receipt.text, /Saved.*\nDelivery unverified/);
  assert.equal((await w.action(again)).ok, false);
  assert.equal(f.snapshot(0).active[0].duration_minutes, 15);
  await f.advance(29);
  assert.equal(f.sent.length, 0);
  await f.advance(1);
  await f.advance(1);
  assert.equal(f.sent.length, 1);
  assert.equal(f.snapshot(0).active.length, 0);
  assert.deepEqual(await f.exchange(retry.bytes), lost);
  assert.equal(f.snapshot(0).revision, 1);
});

test('weekly plan passes OSI validation, overlapping plan rejected and cancellation is local', async (t) => {
  const { tap, f } = await bench(t);
  await tap(0);
  await tap(1);
  await tap(3);
  await tap(0);
  assert.equal(f.snapshot(0).revision, 0);
  await tap(3);
  await tap(1);
  assert.match((await tap(3)).text, /Saved/);
  const row = f.snapshot(0).active[0];
  assert.equal(row.weekdays_mask, 42);
  assert.equal(row.start_time, '06:30');
  await tap(0);
  await tap(1);
  await tap(3);
  await tap(1);
  assert.match((await tap(3)).text, /rejected/);
  assert.equal(f.snapshot(0).revision, 1);
});

test('stale edit and expired request never append', async (t) => {
  const { tap, w, f } = await bench(t);
  await tap(0);
  await tap(1);
  await tap(2);
  const original = (await w.action(3)).bytes;
  const other = Buffer.from(original);
  other[1]++;
  assert.equal((await f.exchange(other))[8], 0);
  assert.match((await tap(0)).text, /Plan changed/);
  await tap(0);
  await tap(1);
  await tap(2);
  await f.advance(6);
  assert.match((await tap(3)).text, /expired/);
  assert.equal(f.snapshot(0).revision, 1);
});

test('out of order, corrupt lengths, missing slots, out-of-range kPa', async (t) => {
  const { w, f } = await bench(t);
  const first = (await w.action(0)).bytes;
  const old = await f.exchange(first);
  const current = await f.exchange((await w.action(1)).bytes);
  for (const bad of [
    old,
    current.subarray(0, 9),
    current.subarray(0, 22),
    Buffer.alloc(37),
    Buffer.from([1, 2]),
  ])
    assert.equal((await w.action(bad)).ok, false);
  assert.equal((await w.action(current)).ok, true);
  for (const bad of [[], [1, 1, 0, 1], [2, 1, 0, 8], [4, 1, 0, 1], [5, 1, 0, 0]])
    await assert.rejects(f.exchange(bad), /invalid request/);
  assert.deepEqual([0, 1.49, 254, 300, null, NaN, -1].map(kPa), [0, 1, 254, 254, 255, 255, 255]);
});

test('loss model separates never received from receipt unknown', () => {
  const scenario = { sf: 12, up: 16, down: 9, trials: 1000 };
  assert.equal(trial(scenario).completed, 1000);
  assert.equal(trial({ ...scenario, late: 1 }).unknown, 1000);
  assert.equal(trial({ ...scenario, loss: 1 }).unknown, 0);
  assert.equal(trial({ ...scenario, loss: 1 }).uplinks, 3000);
  const mixed = trial({ ...scenario, loss: 0.3, late: 0.1 });
  assert.deepEqual(mixed, trial({ ...scenario, loss: 0.3, late: 0.1 }));
  assert.ok(mixed.unknown > 0 && mixed.completed > 700 && mixed.completed < 950);
});

test('all farm sizes fit the EU868 baseline', async () => {
  for (const n of [1, 5, 8, 10, 25, 50]) {
    for (const row of await measure(n)) {
      assert.equal(row.pages, Math.ceil(n / 8));
      assert.equal(row.downBytes, 8 * row.pages + n * 2);
      assert.ok(row.downMs <= row.detailOnlyDownMs);
    }
  }
});

test('paced Class A attempts: a long-range third try can arrive after expiry', async (t) => {
  const { timing } = require('./timing');
  const { w, f, tap } = await bench(t);
  await tap(0);
  await tap(1);
  await tap(2);
  const sent = await w.action(3);
  assert.deepEqual((await w.action(0)).bytes, sent.bytes);
  assert.ok(timing(7).ageSeconds < 60);
  const slow = timing(12);
  assert.ok(slow.ageSeconds > 360);
  await f.advance(Math.floor(slow.ageSeconds / 60));
  assert.match((await tap(0)).text, /expired/);
  assert.equal(f.snapshot(0).revision, 0);
});

test('busy and missed windows consume only the airtime actually transmitted', () => {
  const { channel } = require('./timing');
  const slot = channel({ sf: 12 });
  assert.equal(slot(4, 24).status, 'received');
  assert.equal(slot(4, 24).status, 'busy');
  assert.equal(slot(4, 24, { late: true }).status, 'too late');
  assert.equal(slot(4, 24, { drop: true }).status, 'lost reply');
  assert.equal(slot(4, 24, { miss: true }).status, 'lost uplink');
});

test('USB simulator accepts watch lines, ignores boot chatter and returns matching hex', () => {
  const { execFileSync } = require('node:child_process');
  const trace = execFileSync(process.execPath, [require.resolve('./console'), '--serial'], {
    input: 'boot\nOSI 01010000\r\nOSI 02020001\nOSI 03030001\n',
    encoding: 'utf8',
  })
    .trim()
    .split('\n');
  assert.equal(trace.length, 3);
  assert.deepEqual(
    trace.map((hex) => Buffer.from(hex, 'hex').length),
    [24, 20, 36],
  );
  assert.match(trace[0], /^010100c0/);
  assert.match(trace[1], /^02020001/);
  assert.match(trace[2], /^03030001/);
});
