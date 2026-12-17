'use strict';
// Synthetic, single-watch Class A application endpoint. No listener or live DB option.
const crypto = require('node:crypto');
const { DatabaseSync } = require('node:sqlite');
const valve = '../../conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-valve-control/';
const { tempDb, facade, FIXTURE_EUI } = require(valve + 'test-helpers');
const { handleHttpRequest } = require(valve + 'api');
const { runOnceTick } = require(valve + 'workers');

const kPa = (v) => (v == null || !Number.isFinite(v) || v < 0 ? 255 : v > 253 ? 254 : Math.round(v));
const iso = (minute) => new Date(minute * 60000).toISOString();
const id = (n) => n.toString(16).padStart(16, '0').toUpperCase();

async function farm(size = 8) {
  if (!Number.isInteger(size) || size < 1 || size > 50) throw Error('farm size');
  const { raw, db, path, cleanup } = await tempDb();
  const start = Math.floor(Date.now() / 60000);
  let now = start;
  const zones = [];
  const secret = crypto.randomBytes(32).toString('hex');
  const sent = [];
  const run = (sql, ...args) => raw.prepare(sql).run(...args);
  raw.exec('BEGIN');
  try {
    for (let i = 0; i < size; i++) {
      const sensor = id(1000 + i),
        device = i ? id(i) : FIXTURE_EUI;
      zones.push({ sensor, device });
      run('INSERT INTO irrigation_zones(id,name,user_id) VALUES (?,?,1)', i + 1, 'Plot ' + (i + 1));
      if (i)
        run(
          "INSERT INTO devices(deveui,name,type_id,user_id,created_at,updated_at) VALUES (?,?,'STREGA_VALVE',1,datetime('now'),datetime('now'))",
          device,
          'V' + i,
        );
      run('UPDATE devices SET irrigation_zone_id=? WHERE deveui=?', i + 1, device);
      run(
        "INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,created_at,updated_at) VALUES (?,?,'DRAGINO_LSN50',1,?,datetime('now'),datetime('now'))",
        sensor,
        'S' + i,
        i + 1,
      );
      for (let j = 27; j >= 0; j--) {
        const v = 18 + ((i * 19 + j * 7) % 90);
        run(
          'INSERT INTO device_data(deveui,recorded_at,swt_1,swt_2,swt_3) VALUES (?,?,?,?,?)',
          sensor,
          iso(start - j * 360 - (i === 5 ? 90 : 0)),
          i === 7 || j === 9 ? null : v,
          v - 8,
          v - 13,
        );
      }
    }
    raw.exec('COMMIT');
  } catch (e) {
    cleanup();
    throw e;
  }

  // Exercise the shipped HTTP handler using its existing synthetic test convention.
  async function create(device, body) {
    const payload = Buffer.from(
      JSON.stringify({ userId: 1, username: 't', exp: Date.now() + 60000 }),
    ).toString('base64url');
    const authorization =
      'Bearer ' +
      payload +
      '.' +
      crypto.createHmac('sha256', secret).update(payload).digest('base64url');
    const url = '/api/valves/' + device + '/schedules';
    return handleHttpRequest({
      msg: { req: { method: 'POST', url, headers: { authorization }, body, params: {} }, payload: body },
      Database: function () {
        return facade(new DatabaseSync(path));
      },
      environment: { authTokenSecret: secret, dbPath: path },
      now: new Date(iso(now)),
      warn: console.warn,
      appId: 'synthetic',
      flushQueue: async () => {},
    });
  }
  function snapshot(i) {
    const { sensor, device } = zones[i];
    const data = raw
      .prepare('SELECT * FROM device_data WHERE deveui=? ORDER BY recorded_at DESC LIMIT 1')
      .get(sensor);
    const age = data ? now - Date.parse(data.recorded_at) / 60000 : Infinity;
    const plans = raw.prepare('SELECT * FROM valve_schedules WHERE device_eui=?').all(device);
    // The fixture is append-only. Count is a revision only in this experiment.
    const active = plans.filter(
      (p) => p.enabled && !p.deleted_at && (p.kind === 'WEEKLY' || p.once_state === 'PENDING'),
    );
    const flags = (age > 60 ? 1 : 0) | (active.length ? 2 : 0);
    return { data, flags, revision: plans.length, active };
  }
  const receipts = new Map();
  let page,
    highestPageSequence = -1;
  // Rebuild the synthetic endpoint's volatile state from the committed fixture.
  // A test schedule label is stored atomically by the existing scheduling API.
  async function restart() {
    await tail;
    page = undefined;
    // Keep the session watermark: a pre-restart reply may still be in flight.
    receipts.clear();
    const reopened = new DatabaseSync(path, { readOnly: true });
    try {
      for (const { label } of reopened
        .prepare("SELECT label FROM valve_schedules WHERE label LIKE 'bench:%'")
        .all()) {
        const [, request, stamp] = label.split(':');
        const q = Buffer.from(request, 'hex');
        const reply = Buffer.alloc(9);
        q.copy(reply, 0, 0, 4);
        reply.writeUInt32LE(Number(stamp), 4);
        receipts.set(q.readUInt16LE(1), { q, reply });
      }
    } finally {
      reopened.close();
    }
  }
  async function handle(q) {
    const [op, , , index] = q;
    if (
      ![1, 2, 3, 4].includes(op) ||
      (op === 1 ? ![4, 6].includes(q.length) : q.length !== (op === 4 ? 16 : 4)) ||
      (op === 1 ? index * 8 : index) >= size
    )
      throw Error('invalid request');
    const out = Buffer.alloc(8);
    q.copy(out, 0, 0, 4);
    out.writeUInt32LE(now, 4);
    const reply = (bytes) => Buffer.concat([out, Buffer.from(bytes)]);
    if (op === 1) {
      const cells = [];
      if ((index + 1) * 8 < size) out[3] |= 128;
      for (let i = index * 8; i < Math.min(size, index * 8 + 8); i++) {
        const s = snapshot(i);
        cells.push(kPa(s.data?.swt_1), s.flags);
      }
      const base = page;
      const seq = q.readUInt16LE(1);
      // A repeated or reordered read can observe newer values under an old
      // sequence. Give it a full reply and invalidate that ambiguous base.
      page = seq > highestPageSequence ? { index, seq, cells } : undefined;
      highestPageSequence = Math.max(seq, highestPageSequence);
      if (page && q.length === 6 && base?.index === index && q.readUInt16LE(4) === base.seq) {
        const patch = [0];
        for (let i = 0; i < cells.length; i += 2) {
          if (cells[i] === base.cells[i] && cells[i + 1] === base.cells[i + 1]) continue;
          patch[0] |= 1 << (i / 2);
          patch.push(cells[i], cells[i + 1]);
        }
        if (patch.length < cells.length) return reply(patch);
      }
      out[3] |= (cells.length / 2) << 3;
      return reply(cells);
    }
    const { sensor, device } = zones[index];
    const { data, flags, revision, active } = snapshot(index);
    if (op === 2) {
      const info = Buffer.alloc(12);
      info.set([kPa(data?.swt_1), kPa(data?.swt_2), kPa(data?.swt_3), flags]);
      info.writeUInt16LE(revision, 4);
      const once = active
        .filter((p) => p.kind === 'ONCE')
        .sort((a, b) => a.fire_at.localeCompare(b.fire_at))[0];
      if (once) {
        info.writeUInt32LE(Date.parse(once.fire_at) / 60000, 6);
        info[10] = once.duration_minutes;
      }
      info[11] = active.filter((p) => p.kind === 'WEEKLY').length;
      return reply(active.length ? info : info.subarray(0, 6));
    }
    if (op === 3) {
      const bins = Array.from({ length: 28 }, () => []);
      for (const row of raw
        .prepare('SELECT recorded_at,swt_1 FROM device_data WHERE deveui=? AND swt_1 IS NOT NULL')
        .all(sensor)) {
        const bin = 27 - Math.floor((now - Date.parse(row.recorded_at) / 60000) / 360);
        if (bins[bin]) bins[bin].push(row.swt_1);
      }
      return reply(bins.map((b) => (b.length ? kPa(b.reduce((a, v) => a + v, 0) / b.length) : 255)));
    }
    const key = q.readUInt16LE(1),
      seen = receipts.get(key);
    if (seen) return seen.q.equals(q) ? seen.reply : reply([3]);
    const base = q.readUInt16LE(4),
      issued = q.readUInt32LE(6),
      when = q.readUInt32LE(10);
    const duration_minutes = q[14],
      mask = q[15];
    let status;
    if (base !== revision) status = 1;
    else if (issued > now || now - issued > 5 || (!mask && when <= now)) status = 2;
    else if (!duration_minutes || mask > 127 || (mask && when >= 1440)) status = 3;
    else {
      const body = mask
        ? { kind: 'WEEKLY', weekdays_mask: mask, start_time: iso(when).slice(11, 16), duration_minutes }
        : { kind: 'ONCE', fire_at: iso(when), duration_minutes };
      body.label = 'bench:' + q.toString('hex') + ':' + now;
      const result = await create(device, body);
      status = result.statusCode === 201 ? 0 : 3;
    }
    const result = reply([status]);
    receipts.set(key, { q, reply: result });
    return result;
  }
  // One serial queue includes the revision check, create and reply cache.
  let tail = Promise.resolve();
  function exchange(bytes) {
    const copy = Buffer.from(bytes);
    const result = tail.then(() => handle(copy));
    tail = result.then(
      () => undefined,
      () => undefined,
    );
    return result;
  }
  async function advance(minutes) {
    now += minutes;
    await runOnceTick({
      db,
      now: new Date(iso(now)),
      emit: async (cmd) => sent.push(cmd),
      warn: console.warn,
    });
  }
  return { exchange, advance, restart, sent, snapshot, start, cleanup };
}
module.exports = { farm, kPa };
