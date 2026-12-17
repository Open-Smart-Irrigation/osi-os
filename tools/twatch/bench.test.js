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

test('overview pages fit the EU868 payload budget at every farm size', async () => {
  for (const n of [1, 5, 8, 10, 25, 50]) {
    for (const row of await measure(n)) {
      assert.equal(row.pages, Math.ceil(n / 8));
      assert.equal(row.downBytes, 8 * row.pages + n * 2);
      assert.ok(row.downMs <= row.detailOnlyDownMs);
      assert.equal(row.unchangedBytes, 9);
      assert.equal(row.oneChangeBytes, n === 1 ? 10 : 11);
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
    [24, 14, 36],
  );
  assert.match(trace[0], /^010100c0/);
  assert.match(trace[1], /^02020001/);
  assert.match(trace[2], /^03030001/);
});

test('watch refresh patches one row, rejects invalid deltas and survives a lost reply', async (t) => {
  const { f, w, tap } = await bench(t);
  const original = await tap(0);
  const refresh = await w.action(3);
  assert.equal(refresh.bytes.length, 6);
  const unchanged = await f.exchange(refresh.bytes);
  assert.equal(unchanged.length, 9);
  assert.equal((await w.action(unchanged)).text, original.text);
  await tap(1);
  await tap(2);
  await tap(3);
  const back = await w.action(0);
  const changed = await f.exchange(back.bytes);
  assert.equal(changed.length, 11);
  assert.equal(changed[8], 1);
  assert.equal((await w.action(changed.subarray(0, 10))).ok, false);
  assert.match((await w.action(changed)).text, /01   18 kPa  plan/);
  const next = await w.action(3);
  await f.exchange(next.bytes); // Drop the delta after the gateway advanced its base.
  const retry = await w.action(0);
  assert.deepEqual(retry.bytes, next.bytes);
  const full = await f.exchange(retry.bytes);
  assert.equal(full.length, 24);
  assert.match((await w.action(full)).text, /01   18 kPa  plan/);
});

test('one-slot last page rejects masks outside the page and recovers on gateway restart', async (t) => {
  const { f, w, tap } = await bench(t, 9);
  await tap(0);
  await tap(2);
  const refresh = await w.action(3);
  const reply = await f.exchange(refresh.bytes);
  assert.equal(reply.length, 9);
  reply[8] = 2;
  assert.equal((await w.action(Buffer.concat([reply, Buffer.from([30, 0])]))).ok, false);
  await f.restart();
  const retry = await w.action(0);
  const full = await f.exchange(retry.bytes);
  assert.equal(full.length, 10);
  assert.match((await w.action(full)).text, /09 /);
});

test('recover a committed create from the disposable DB after a lost reply and restart', async (t) => {
  const { f, w, tap } = await bench(t);
  await tap(0);
  await tap(1);
  await tap(2);
  const bytes = (await w.action(3)).bytes;
  const lost = await f.exchange(bytes);
  await f.advance(31);
  await f.restart();
  const retry = await f.exchange(bytes);
  assert.deepEqual(retry, lost);
  assert.equal(retry[8], 0);
  assert.equal(f.snapshot(0).revision, 1);
  const collision = Buffer.from(bytes);
  collision[3] = 1;
  assert.equal((await f.exchange(collision))[8], 3);
  assert.equal(f.snapshot(1).revision, 0);
  await f.advance(1);
  assert.equal(f.sent.length, 1);
});

test('coordinating the first RX1 window avoids a busy reply at all bench spreading factors', () => {
  const { schedule } = require('./timing');
  for (const sf of [7, 10, 12]) {
    const a = schedule({ sf, coordinate: false });
    const b = schedule({ sf, coordinate: true });
    assert.equal(a.attempts[0].status, 'busy');
    assert.equal(a.attempts.length, 2);
    assert.equal(b.attempts.length, 1);
    assert.equal(b.outcome, 'confirmed');
    assert.ok(b.elapsed < a.elapsed);
    assert.ok(b.upMs < a.upMs);
  }
});

test('paced trace matches native watch and SQLite for loss, expiry, delayed RX1 and receipt retries', async (t) => {
  const { schedule } = require('./timing');
  for (const [faults, outcome] of [
    [[{ miss: true }, { miss: true }], 'expired'],
    [[{ drop: true }, { miss: true }], 'confirmed'],
    [[{ late: true }, { drop: true }, { drop: true }], 'savedUnknown'],
    [Array(3).fill({ miss: true }), 'unreached'],
    [[{ miss: true }, { miss: true }, { drop: true }], 'expiredUnknown'],
  ]) {
    const trace = schedule({ sf: 12, coordinate: true, detailBytes: 14, faults });
    assert.equal(trace.outcome, outcome);
    const { f, w, tap } = await bench(t);
    await tap(0);
    await tap(1);
    await tap(2);
    const create = await w.action(3);
    let minute = 0;
    for (const [i, a] of trace.attempts.entries()) {
      await f.advance(a.ageMinutes - minute);
      minute = a.ageMinutes;
      const attempt = i ? await w.action(0) : create;
      assert.deepEqual(attempt.bytes, create.bytes);
      if (a.status === 'lost uplink') continue;
      const reply = await f.exchange(attempt.bytes);
      assert.equal(reply[8], outcome.startsWith('expired') ? 2 : 0);
      if (a.status === 'received') assert.equal((await w.action(reply)).ok, true);
    }
    assert.equal(f.snapshot(0).revision, Number(['confirmed', 'savedUnknown'].includes(outcome)));
  }
});

test('paired sweep counts every transaction and captures expiry tradeoff', () => {
  const { sweep } = require('./timing');
  const rows = sweep(12, 0.3);
  assert.deepEqual(rows, sweep(12, 0.3));
  for (const r of rows)
    assert.equal(r.confirmed + r.savedUnknown + r.expired + r.expiredUnknown + r.unreached, r.trials);
  assert.equal(rows[0].unreached, rows[1].unreached);
  assert.ok(rows[0].busy > 0);
  assert.equal(rows[1].busy, 0);
  assert.ok(rows[1].uplinks < rows[0].uplinks);
  assert.ok(rows[1].expired + rows[1].expiredUnknown > rows[0].expired + rows[0].expiredUnknown);
});

test('short detail clears old fields and a truncated active schedule cannot masquerade as empty', async (t) => {
  const { f, w, tap } = await bench(t);
  await tap(0);
  await tap(1);
  await tap(2);
  await tap(3);
  await tap(0);
  const q = await w.action(1);
  const full = await f.exchange(q.bytes);
  assert.equal(full.length, 20);
  assert.equal((await w.action(full.subarray(0, 14))).ok, false);
  assert.match((await w.action(full)).text, /Once /);
  await tap(0);
  await tap(0);
  const empty = await f.exchange((await w.action(1)).bytes);
  assert.equal(empty.length, 14);
  const screen = await w.action(empty);
  assert.equal(screen.ok, true);
  assert.doesNotMatch(screen.text, /Once /);
  assert.match(screen.text, /Weekly plans   0/);
});

test('compact detail reduces gateway cooldown without spending another uplink', () => {
  const { sweep } = require('./timing');
  const normal = sweep(12, 0.3, 20)[1];
  const compact = sweep(12, 0.3, 14)[1];
  assert.equal(compact.uplinks, normal.uplinks);
  assert.ok(compact.expired < normal.expired);
  assert.ok(compact.confirmed > normal.confirmed);
});

test('duplicate overview uplink cannot silently replace the base the watch received', async (t) => {
  const { w, f, tap } = await bench(t);
  const request = (await w.action(0)).bytes;
  const original = await f.exchange(request);
  await w.action(original);
  await f.advance(61);
  await f.exchange(request);
  const updated = await tap(3);
  assert.match(updated.text, /01   18 kPa  old/);
});

test('a delayed overview survives a duplicate request across a simulated restart', async (t) => {
  const { w, f, tap } = await bench(t);
  const request = (await w.action(0)).bytes;
  const delayed = await f.exchange(request);
  await f.advance(61);
  await f.restart();
  const duplicate = await f.exchange(request);
  assert.equal((await w.action(delayed)).ok, true);
  assert.equal((await w.action(duplicate)).ok, false);
  assert.match((await tap(3)).text, /01   18 kPa  old/);
});
