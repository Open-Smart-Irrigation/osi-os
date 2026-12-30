'use strict';
// The time a gateway without network starts with: osi-clock-floor, its service
// and the NTP hook, together with the image's own sysfixtime.
//
// The real scripts run on a scratch root to which their absolute paths are
// rewritten. date, touch, sleep, hwclock and fsync are stand-ins on a made-up
// clock. A file reaches the "card" only through fsync or umount, and a power
// cut leaves what is on the card.
//
// Not covered: the image's own BusyBox, procd and ntpd, and a real card or
// clock chip. The first boot in the emulator and the boards do that.
//
// OSI_TEST_SH names another shell, as in test-import-startup.js.
const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');
const { spawnSync } = require('node:child_process');

const REPO = path.resolve(__dirname, '..');
const SHELL = process.env.OSI_TEST_SH || '/bin/sh';
const PROFILES = ['bcm2712', 'bcm2709'].map((name) => path.join(REPO, `conf/full_raspberrypi_bcm27xx_${name}/files`));
const BASE = path.join(REPO, 'openwrt/package/base-files/files');
const FLOOR = 'etc/osi-clock-floor';
const HOOK = 'etc/hotplug.d/ntp/70-osi-irrigation-clock';
const H = 3600;
// What the service asks of the program: first save, then every so many seconds.
const [FIRST, EVERY] = [60, 600];
const at = (text) => Date.parse(`${text}Z`) / 1000;
const iso = (seconds) => new Date(seconds * 1000).toISOString().slice(0, 16);

const STAND_INS = {
  date: `case "$1" in
+%s) cat "$OSI_TEST_ROOT/clock" ;;
-s) echo "\${2#@}" >"$OSI_TEST_ROOT/clock" ;;
-r) /usr/bin/stat -L -c %Y "$2" ;;
*) echo "clock $(cat "$OSI_TEST_ROOT/clock")" ;;
esac`,
  touch: `[ ! -e "$OSI_TEST_ROOT/closed" ] || exit 1
/usr/bin/touch -d "@$(cat "$OSI_TEST_ROOT/clock")" "$1"`,
  fsync: `[ ! -e "$OSI_TEST_ROOT/full" ] || exit 1
/usr/bin/cp -p "$1" "$OSI_TEST_ROOT/card/"`,
  hwclock: `case "$1" in
-s) cat "$OSI_TEST_ROOT/rtc0" >"$OSI_TEST_ROOT/clock" ;;
-w) cat "$OSI_TEST_ROOT/clock" >"$OSI_TEST_ROOT/rtc0" ;;
*) exit 1 ;;
esac`,
  // One line of "naps" per sleep that returns; without one the power goes.
  sleep: `echo "$1" >>"$OSI_TEST_ROOT/slept"
[ -s "$OSI_TEST_ROOT/naps" ] || { kill -9 "$PPID"; exit 1; }
/usr/bin/sed -i 1d "$OSI_TEST_ROOT/naps"
echo $(($(cat "$OSI_TEST_ROOT/clock") + $1)) >"$OSI_TEST_ROOT/clock"`,
  logger: 'echo "$*" >>"$OSI_TEST_ROOT/log"',
  // What is still in memory gets to the card, then nothing more does.
  umount: '/usr/bin/cp -p "$OSI_TEST_ROOT"/etc/osi-clock-floor "$OSI_TEST_ROOT/card/" 2>/dev/null; : >"$OSI_TEST_ROOT/closed"',
  sync: ':',
};

class Gateway {
  // clock: where the clock stands; setting: the time of the newest file under
  // /etc; chip: a clock chip that goes on without power, as on the Pi 5.
  constructor(t, { clock, setting, chip = false, change = (name, text) => text, without = [] }) {
    this.root = fs.mkdtempSync(path.join(os.tmpdir(), 'osi-clock-floor-'));
    t.after(() => fs.rmSync(this.root, { recursive: true, force: true }));
    for (const dir of ['bin', 'card', 'run', 'etc/init.d', 'etc/hotplug.d/ntp', 'usr/libexec']) fs.mkdirSync(this.at(dir), { recursive: true });
    for (const [name, body] of Object.entries(STAND_INS)) fs.writeFileSync(this.at(`bin/${name}`), `#!/bin/sh\n${body}\n`, { mode: 0o755 });
    this.stops = [];
    for (const [from, name] of [[BASE, 'etc/init.d/sysfixtime'], [BASE, 'etc/init.d/umount'],
      [PROFILES[0], 'etc/init.d/osi-clock-floor'], [PROFILES[0], 'usr/libexec/osi-clock-floor'], [PROFILES[0], HOOK]]) {
      const source = path.join(from, name);
      if (without.includes(name) || !fs.existsSync(source)) continue;
      const text = change(name, fs.readFileSync(source, 'utf8'));
      const stop = /^STOP=(\d+)$/m.exec(text);
      if (stop) this.stops.push(`K${stop[1]}${path.basename(name)}`);
      fs.writeFileSync(this.at(name), text.replace(/^#!.*\n/, '#!/bin/sh\n')
        .replace(/(^|[\s"'=])(\/(?:etc|usr\/libexec)\/?)/gm, `$1${this.root}$2`)
        .replace(/find \/etc/g, `find ${this.root}/etc`)
        .replace(/\/dev\/rtc0/g, this.at('rtc0')).replace(/\/sbin\/hwclock/g, this.at('bin/hwclock'))
        .replace(/\/bin\/umount/g, this.at('bin/umount')), { mode: 0o755 });
    }
    fs.writeFileSync(this.at('etc/setting'), 'a setting\n');
    for (const dir of ['etc/init.d', 'etc/hotplug.d/ntp']) for (const f of fs.readdirSync(this.at(dir))) fs.utimesSync(this.at(dir, f), 1, 1);
    fs.utimesSync(this.at('etc/setting'), at(setting), at(setting));
    if (chip) fs.writeFileSync(this.at('rtc0'), `${at(clock)}\n`);
    this.clock = at(clock);
  }

  at(...names) { return path.join(this.root, ...names); }

  get clock() { return Number(fs.readFileSync(this.at('clock'), 'utf8')); }

  set clock(value) { fs.writeFileSync(this.at('clock'), `${value}\n`); }

  get chip() { return Number(fs.readFileSync(this.at('rtc0'), 'utf8')); }

  get floor() { return fs.existsSync(this.at(FLOOR)) ? fs.statSync(this.at(FLOOR)).mtimeMs / 1000 : null; }

  set floor(value) {
    fs.writeFileSync(this.at(FLOOR), '');
    fs.utimesSync(this.at(FLOOR), value, value);
    fs.cpSync(this.at(FLOOR), this.at('card/osi-clock-floor'), { preserveTimestamps: true });
  }

  get log() { return fs.existsSync(this.at('log')) ? fs.readFileSync(this.at('log'), 'utf8') : ''; }

  sh(script, args = [], env = {}) {
    return spawnSync(SHELL.split(' ')[0], [...SHELL.split(' ').slice(1), '-c', script, 'test', ...args], {
      encoding: 'utf8', timeout: 20000,
      env: { PATH: `${this.at('bin')}:/usr/bin:/bin`, OSI_TEST_ROOT: this.root, ...env },
    });
  }

  program(...args) { return this.sh(`. ${this.at('usr/libexec/osi-clock-floor')}`, args); }

  service(name, action) { return this.sh(`initscript=x; . ${this.at('etc/init.d', name)}; ${action}`); }

  boot() {
    fs.rmSync(this.at('closed'), { force: true });
    const result = this.service('sysfixtime', 'boot');
    assert.equal(result.stderr, '');
    return this.clock;
  }

  // The service from its start until the power goes, that many seconds later.
  run(seconds) {
    const end = this.clock + seconds;
    if (fs.existsSync(this.at('usr/libexec/osi-clock-floor'))) {
      const naps = seconds < FIRST ? 0 : 1 + Math.floor((seconds - FIRST) / EVERY);
      fs.writeFileSync(this.at('naps'), 'nap\n'.repeat(naps));
      this.program('loop', String(FIRST), String(EVERY));
    }
    this.clock = end;
    if (fs.existsSync(this.at('rtc0'))) fs.writeFileSync(this.at('rtc0'), `${this.chip + seconds}\n`);
  }

  ntp(time, env = {}) {
    if (time !== undefined) this.clock = time;
    return this.sh(`. ${this.at(HOOK)}`, [], { ACTION: 'stratum', stratum: '3', OSI_IRRIGATION_CLOCK_MARKER: this.at('run/marker.json'),
      OSI_IRRIGATION_CLOCK_BOOT_ID: 'boot-a', OSI_IRRIGATION_CLOCK_UPTIME_MS: '50000', ...env });
  }

  // Power cut, or the end of a clean stop: memory is gone, the kernel starts at 1970.
  cut() {
    fs.rmSync(this.at(FLOOR), { recursive: true, force: true });
    if (fs.existsSync(this.at('card/osi-clock-floor'))) fs.cpSync(this.at('card/osi-clock-floor'), this.at(FLOOR), { preserveTimestamps: true });
    this.clock = 0;
  }

  stop() {
    for (const link of [...this.stops].sort()) {
      const name = link.slice(3);
      const result = this.service(name, name === 'osi-clock-floor' ? 'stop_service' : 'stop');
      assert.equal(result.signal, null, `${name}: ${result.stderr}`);
    }
    this.cut();
  }
}

test('power cut every 12 h without network: the clock goes on, at most ten minutes behind', (t) => {
  const start = '2026-12-26T14:00';
  // What happens today: every start is at 14:00 again, and 06:00 never comes.
  const today = new Gateway(t, { clock: start, setting: start, without: ['usr/libexec/osi-clock-floor'] });
  for (let n = 0; n < 4; n += 1) {
    assert.equal(iso(today.boot()), start);
    today.run(12 * H);
    assert.ok(today.clock < at('2026-12-27T06:00'));
    today.cut();
  }
  const gateway = new Gateway(t, { clock: start, setting: start });
  let real = at(start);
  for (let n = 0; n < 4; n += 1) {
    const clock = gateway.boot();
    assert.ok(clock <= real && real - clock <= n * EVERY, `start ${n}: ${iso(clock)} for ${iso(real)}`);
    gateway.run(12 * H);
    real += 12 * H;
    gateway.cut();
  }
  assert.ok(gateway.boot() > at('2026-12-28T06:00'), iso(gateway.clock));
  assert.deepEqual(fs.readFileSync(gateway.at('slept'), 'utf8').split('\n').slice(0, 3), ['60', '600', '600']);
});

// A daily check refuses while the clock is behind the newest reading, so the
// clock has to get past it even when the power never stays for long.
test('many short power cuts without network: every start is later than the one before', (t) => {
  for (const [minutes, gain] of [[2, 60], [9, 60], [15, 660]]) {
    const gateway = new Gateway(t, { clock: '1970-01-01T00:00', setting: '2026-12-26T05:00' });
    let clock = gateway.boot();
    for (let n = 0; n < 6; n += 1) {
      gateway.run(minutes * 60);
      gateway.cut();
      assert.equal(gateway.boot() - clock, gain, `${minutes} min of power, start ${n + 2}`);
      clock = gateway.clock;
    }
  }
});

test('a power cut in the first minute changes nothing', (t) => {
  const gateway = new Gateway(t, { clock: '1970-01-01T00:00', setting: '2026-12-26T14:00' });
  gateway.boot();
  gateway.run(59);
  assert.equal(gateway.floor, null);
  gateway.cut();
  assert.equal(iso(gateway.boot()), '2026-12-26T14:00');
});

test('a clean restart without network does not turn the clock back', (t) => {
  const gateway = new Gateway(t, { clock: '2026-12-26T14:00', setting: '2026-12-25T08:00' });
  gateway.run(300);
  const before = gateway.clock;
  assert.deepEqual([...gateway.stops].sort(), ['K89osi-clock-floor', 'K90sysfixtime', 'K90umount']);
  gateway.stop();
  assert.equal(gateway.boot(), before);
  // The same with the save behind umount: the card is closed and the time is lost.
  const late = new Gateway(t, { clock: '2026-12-26T14:00', setting: '2026-12-25T08:00',
    change: (name, text) => (name === 'etc/init.d/osi-clock-floor' ? text.replace('STOP=89', 'STOP=91') : text) });
  late.run(59);
  late.stop();
  assert.equal(iso(late.boot()), '2026-12-25T08:00');
});

test('a card without the file starts, and the file is an empty regular one, 0600', (t) => {
  const gateway = new Gateway(t, { clock: '1970-01-01T00:00', setting: '2026-12-26T14:00' });
  assert.equal(iso(gateway.boot()), '2026-12-26T14:00');
  assert.equal(gateway.floor, null);
  gateway.run(700);
  const stat = fs.lstatSync(gateway.at(FLOOR));
  assert.ok(stat.isFile());
  assert.equal(stat.size, 0);
  assert.equal(stat.mode & 0o777, 0o600);
  assert.equal(iso(gateway.floor), '2026-12-26T14:11');
  assert.equal(gateway.log, '');
});

test('the content is ignored, and a link or a wrong mode does not stay', (t) => {
  const gateway = new Gateway(t, { clock: '2026-12-26T14:00', setting: '2026-12-26T13:00' });
  fs.writeFileSync(gateway.at(FLOOR), '\0\xff 9999999999\n', { mode: 0o666 });
  fs.chmodSync(gateway.at(FLOOR), 0o666);
  assert.equal(gateway.program('save').status, 0);
  assert.equal(fs.statSync(gateway.at(FLOOR)).mode & 0o777, 0o600);
  assert.equal(gateway.floor, gateway.clock);
  gateway.cut();
  assert.equal(iso(gateway.boot()), '2026-12-26T14:00');

  const target = gateway.at('elsewhere');
  for (const present of [true, false]) {
    fs.rmSync(gateway.at(FLOOR));
    if (present) fs.writeFileSync(target, 'x'); else fs.rmSync(target);
    fs.symlinkSync(target, gateway.at(FLOOR));
    assert.equal(gateway.ntp().status, 0);
    assert.ok(fs.lstatSync(gateway.at(FLOOR)).isFile());
    assert.equal(fs.existsSync(target), present);
  }
});

test('a full, read-only or broken place stops neither start, service, hook nor stop', (t) => {
  for (const fault of ['full', 'closed', 'folder']) {
    const gateway = new Gateway(t, { clock: '2026-12-26T14:00', setting: '2026-12-26T13:00' });
    if (fault === 'folder') fs.mkdirSync(gateway.at(FLOOR)); else fs.writeFileSync(gateway.at(fault), '');
    assert.equal(gateway.program('save').status, 1, fault);
    assert.match(gateway.log, /^-t osi-clock-floor cannot save the time in .*osi-clock-floor\n$/, fault);
    assert.equal(gateway.ntp().status, 0, fault);
    assert.equal(JSON.parse(fs.readFileSync(gateway.at('run/marker.json'), 'utf8')).stratum, 3, fault);
    fs.writeFileSync(gateway.at('naps'), 'nap\nnap\nnap\n');
    gateway.program('loop', '60', '600');
    assert.equal(fs.readFileSync(gateway.at('slept'), 'utf8'), '60\n600\n600\n600\n', `${fault}: the loop goes on`);
    const before = iso(gateway.clock);
    gateway.stop();
    // A card that only refused the sync still gets the time from umount.
    assert.equal(iso(gateway.boot()), fault === 'full' ? before : '2026-12-26T13:00', fault);
  }
});

test('the hook without the program works as before', (t) => {
  const gateway = new Gateway(t, { clock: '2026-12-26T14:00', setting: '2026-12-26T13:00', without: ['usr/libexec/osi-clock-floor'] });
  const result = gateway.ntp();
  assert.deepEqual([result.status, result.stderr], [0, '']);
  assert.equal(JSON.parse(fs.readFileSync(gateway.at('run/marker.json'), 'utf8')).stratum, 3);
  assert.equal(gateway.floor, null);
});

test('NTP writes at once when the file is missing or ahead, else once an hour', (t) => {
  const gateway = new Gateway(t, { clock: '2026-12-26T14:00', setting: '2026-12-26T13:00' });
  const now = gateway.clock;
  for (const [action, stratum] of [['unsync', '16'], ['step', '3'], ['periodic', '3'], ['stratum', '0'], ['stratum', '16'], ['stratum', '']]) {
    assert.equal(gateway.ntp(now, { ACTION: action, stratum }).status, 0);
    assert.equal(gateway.floor, null, `${action} ${stratum}`);
  }
  gateway.ntp(now);
  assert.equal(gateway.floor, now, 'missing');
  for (const later of [0, 1, 1800, 3599]) {
    gateway.ntp(now + later);
    assert.equal(gateway.floor, now, `${later} s later`);
  }
  gateway.ntp(now + 3600);
  assert.equal(gateway.floor, now + 3600, 'an hour later');
  gateway.ntp(now + 3599);
  assert.equal(gateway.floor, now + 3599, 'one second ahead');
  gateway.ntp(now - 400 * 24 * H);
  assert.equal(gateway.floor, now - 400 * 24 * H, 'a year ahead');
  gateway.cut();
  assert.equal(gateway.floor, now - 400 * 24 * H, 'on the card');
});

test('file and clock chip in the future: NTP corrects the file, a clean stop the chip', (t) => {
  const real = at('2026-12-26T14:00');
  const gateway = new Gateway(t, { clock: '2028-01-01T00:00', setting: '2026-12-26T13:00', chip: true });
  gateway.floor = at('2028-01-01T00:00');
  assert.equal(iso(gateway.boot()), '2028-01-01T00:00');
  gateway.ntp(real);
  assert.equal(gateway.floor, real);
  assert.equal(iso(gateway.chip), '2028-01-01T00:00', 'the hook does not write the chip');
  gateway.stop();
  assert.equal(gateway.chip, real);
  assert.equal(gateway.boot(), real);
});

test('a clock 20 months ahead at the start: the first save keeps it, internet time puts the file right at once', (t) => {
  const real = at('2026-12-26T14:00');
  for (const chip of [false, true]) {
    const gateway = new Gateway(t, { clock: '1970-01-01T00:00', setting: '2028-08-26T14:00' });
    if (chip) fs.writeFileSync(gateway.at('rtc0'), `${at('2028-08-26T14:00')}\n`);
    gateway.boot();
    gateway.run(FIRST);
    assert.equal(iso(gateway.floor), '2028-08-26T14:01', 'nothing on the gateway can tell that this is wrong');
    gateway.ntp(real + FIRST);
    assert.equal(gateway.floor, real + FIRST);
    gateway.cut();
    assert.equal(gateway.floor, real + FIRST, 'also on the card');
  }
});

// Two results the design accepts, written down before the first run.
test('accepted: a future file, NTP, then a power cut: right without a chip, future with one until NTP', (t) => {
  const real = at('2026-12-26T14:00');
  for (const chip of [false, true]) {
    const gateway = new Gateway(t, { clock: '2028-01-01T00:00', setting: '2026-12-26T13:00', chip });
    gateway.floor = at('2028-01-01T00:00');
    gateway.boot();
    gateway.ntp(real);
    gateway.cut();
    assert.equal(iso(gateway.boot()), chip ? '2028-01-01T00:00' : '2026-12-26T14:00');
    gateway.run(700);
    gateway.ntp(real + 700);
    assert.equal(gateway.clock, real + 700);
    assert.equal(gateway.floor, chip ? real + 700 : real + 660);
  }
});

test('accepted: a clock set back by hand is kept over a restart without network', (t) => {
  const gateway = new Gateway(t, { clock: '2026-12-26T14:00', setting: '2026-12-01T00:00' });
  gateway.run(700);
  gateway.clock = at('2026-12-20T09:00');
  gateway.stop();
  assert.equal(iso(gateway.boot()), '2026-12-20T09:00');
});

test('every profile ships the same files, executable, and none ships the time file', () => {
  for (const name of ['usr/libexec/osi-clock-floor', 'etc/init.d/osi-clock-floor', HOOK]) {
    for (const profile of PROFILES) {
      assert.deepEqual(fs.readFileSync(path.join(profile, name)), fs.readFileSync(path.join(PROFILES[0], name)), name);
      assert.equal(fs.statSync(path.join(profile, name)).mode & 0o100, 0o100, name);
    }
  }
  for (const profile of PROFILES) assert.equal(fs.existsSync(path.join(profile, FLOOR)), false);
  assert.match(fs.readFileSync(path.join(PROFILES[0], 'etc/init.d/osi-clock-floor'), 'utf8'),
    /^\tprocd_set_param command \/usr\/libexec\/osi-clock-floor loop 60 600$/m);
});

test('DENDRO does not water again after a cut, with or without a saved clock, including Kolkata', t => {
  const { decide } = require(path.join(PROFILES[0], 'usr/share/node-red/osi-daily-scheduler/decision'));
  // No network after the cut, so nothing has confirmed the clock.
  const noMarker = { require: () => ({ ok: false, error: 'no time marker' }) };
  for (const [check, floor] of [['06:00', '2026-12-26T05:20'], ['00:30', '2026-12-25T23:40']]) {
    const trigger = at('2026-12-26T' + check);
    function decision(time, last) {
      const when = time * 1000;
      class Clock extends Date {
        constructor(...args) { super(...(args.length ? args : [when])); }
        static now() { return when; }
      }
      return decide({
        zone: { user_id: 1, zone_id: 1, trigger_metric: 'DENDRO', valve_deveui: 'test', last_triggered_at: last },
        payload: [{ irrigation_action: 'maintain', analytics_computed_at: new Date((trigger - 60) * 1000).toISOString() }]
      }, { Date: Clock, node: { warn() {} }, env: { get() {} }, osiLib: noMarker });
    }
    const last = new Date(trigger * 1000).toISOString();
    assert.equal(decision(trigger, null)[0].payload.data.action, 'OPEN_FOR_DURATION');
    for (const saved of [false, true]) {
      const gateway = new Gateway(t, { clock: iso(at(floor) - FIRST), setting: '2026-12-25T00:00' });
      if (saved) gateway.run(FIRST);
      gateway.clock = trigger + 1;
      gateway.cut();
      const boot = gateway.boot();
      const next = boot <= trigger - 86400 ? trigger - 86400 : trigger;
      assert.ok(boot <= next);
      const [cmd, event] = decision(next, last);
      assert.equal(cmd, null);
      // Without a saved clock the next check is a day behind the recommendation.
      assert.match(event.topic, saved ? /clock_jump_backward_suppressed/ : /clock_behind_dendro_data/);
    }
  }
});
