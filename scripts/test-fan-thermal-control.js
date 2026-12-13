#!/usr/bin/env node
// Fan and thermal control (0.9 fan fix): osi-health-helper findFanControl,
// readFanState, applyFanSpeed and enforceThermalSafety, and every path that
// reaches them (Fan Control, System Stats, Build Heartbeat, Persist Gateway
// Health, the SET_FAN command), on both maintained profiles.
//
// Hermetic: the helper takes the fs module as an argument and every node runs
// against an in-memory sysfs. Nothing here reads or writes the real host, and
// this suite proves nothing about real hardware. The "kernel" below is a model
// of the Linux 6.6.86 thermal core for the Pi 5 fan, written from
// drivers/thermal/{thermal_core,thermal_helpers,gov_step_wise,gov_user_space}.c,
// the OpenWrt sticky-hysteresis patch (950-0887), drivers/hwmon/pwm-fan.c and the
// device tree cooling maps (every trip maps to exactly one cooling state, so
// lower == upper). It keeps what the earlier level-driven model hid:
// per-trip targets and their `initialized` flag, the cooling device's `updated`
// flag, and the fact that a pwm1 write changes the fan without telling the
// thermal core. Real-fan behaviour is a separate, gated hardware step.
// Run: node --test scripts/test-fan-thermal-control.js
'use strict';
const test = require('node:test');
const assert = require('node:assert/strict');
const crypto = require('node:crypto');
const fs = require('node:fs');
const path = require('node:path');

const REPO = path.resolve(__dirname, '..');
const PROFILES = ['bcm2712', 'bcm2709'];
const shareDir = (profile) => path.join(REPO, `conf/full_raspberrypi_bcm27xx_${profile}/files/usr/share`);
const helperFor = (profile) => require(path.join(shareDir(profile), 'node-red/osi-health-helper'));
const flowsFor = (profile) => JSON.parse(fs.readFileSync(path.join(shareDir(profile), 'flows.json'), 'utf8'));
const helper = helperFor('bcm2712');

const HW = '/sys/class/hwmon/hwmon2';
const TZ = '/sys/class/thermal/thermal_zone0';

function enoent(file) {
  return Object.assign(new Error('ENOENT: no such file or directory, ' + file), { code: 'ENOENT' });
}
const eio = (what, file) => Object.assign(new Error('EIO ' + what + ' ' + file), { code: 'EIO' });

// ------------------------------------------------------------ kernel model
const FAN_LEVELS = [0, 75, 125, 175, 250];
const TRIP_C = [50000, 60000, 67500, 75000];
const TRIP_HYST = 5000;
const CRITICAL_C = 110000;
const NO_TARGET = -1;
const TEMP_INVALID = -274000;
// pwm-fan: the cooling state is the highest level not above the written pwm.
const pwmState = (pwm) => FAN_LEVELS.reduce((state, level, i) => (pwm >= level ? i : state), 0);
// What the governor settles on for a temperature, ignoring hysteresis.
const levelFor = (celsius) => (celsius >= 75 ? 250 : celsius >= 67.5 ? 175 : celsius >= 60 ? 125 : celsius >= 50 ? 75 : 0);

function attachKernel(api, store) {
  const k = {
    instances: TRIP_C.map((c, i) => ({ temp: c, state: i + 1, target: NO_TARGET, initialized: false })),
    updated: false,
    temperature: TEMP_INVALID,
    last: TEMP_INVALID,
    fanState: pwmState(Number(store.get(HW + '/pwm1') || 0)),
    shutdown: false,
  };
  const setCooling = (state) => { k.fanState = state; store.set(HW + '/pwm1', String(FAN_LEVELS[state])); };
  const coolingUpdate = () => {
    if (k.updated) return;
    let target = 0;
    for (const inst of k.instances) if (inst.target !== NO_TARGET && inst.target > target) target = inst.target;
    if (target !== k.fanState) setCooling(target);
    k.updated = true;
  };
  // One thermal poll (__thermal_zone_device_update): nothing happens while the
  // zone is disabled, the critical trip acts under any policy, and only
  // step_wise changes targets.
  k.poll = () => {
    if (store.get(TZ + '/mode') !== 'enabled') return;
    k.last = k.temperature;
    k.temperature = Number(store.get(TZ + '/temp'));
    if (k.temperature >= CRITICAL_C) k.shutdown = true;
    if (store.get(TZ + '/policy') !== 'step_wise') return;
    const trend = k.temperature > k.last ? 'raising' : k.temperature < k.last ? 'dropping' : 'stable';
    for (const inst of k.instances) {
      const old = inst.target;
      const throttle = k.temperature >= inst.temp || (k.temperature >= inst.temp - TRIP_HYST && old === inst.state);
      let next = old;
      if (!inst.initialized) next = throttle ? inst.state : NO_TARGET;
      else if (throttle) { if (trend === 'raising') next = inst.state; }
      else if (trend === 'dropping') next = k.fanState <= inst.state ? NO_TARGET : inst.state;
      inst.target = next;
      if (inst.initialized && old === next) continue;
      inst.initialized = true;
      k.updated = false;
      coolingUpdate();
    }
  };
  api.kernel = k;
  api.kernelTick = k.poll;
  return k;
}

// In-memory sysfs. files: path -> string. dirs derive from the file keys.
// options: failWrite(path, value) -> true throws EIO (the attempt is logged);
// ignoreWrite(path, value) -> true accepts the write and changes nothing;
// readError(path) / readdirError(dir) -> true throws EIO.
// A write of "disabled" to a thermal zone mode is recorded in neverWritten:
// no code path of this PR may do that.
function makeSysfs(files, options = {}) {
  const store = new Map(Object.entries(files));
  const writes = [];
  const neverWritten = [];
  const children = (dir) => {
    const prefix = dir.endsWith('/') ? dir : dir + '/';
    const out = new Set();
    for (const key of store.keys()) {
      if (key.startsWith(prefix)) out.add(key.slice(prefix.length).split('/')[0]);
    }
    for (const extra of (options.extraDirs || [])) {
      if (extra.startsWith(prefix)) out.add(extra.slice(prefix.length).split('/')[0]);
    }
    return [...out];
  };
  const isDir = (p) => children(p).length > 0;
  const api = {
    store,
    writes,
    neverWritten,
    readdirSync(dir) {
      if (options.readdirError && options.readdirError(dir)) throw eio('readdir', dir);
      if (!isDir(dir)) throw enoent(dir);
      return children(dir);
    },
    readFileSync(file) {
      if (options.readError && options.readError(file)) throw eio('read', file);
      if (!store.has(file)) throw enoent(file);
      return store.get(file) + '\n';
    },
    accessSync(file) {
      if (!store.has(file) && !isDir(file)) throw enoent(file);
    },
    writeFileSync(file, value) {
      const text = String(value);
      writes.push([file, text]);
      if (file.endsWith('/mode') && text === 'disabled') neverWritten.push(file + '=' + text);
      if (options.failWrite && options.failWrite(file, text)) throw eio('write', file);
      if (options.ignoreWrite && options.ignoreWrite(file, text)) return;
      if (api.kernel && file === TZ + '/mode') {
        if (text !== 'enabled' && text !== 'disabled') throw Object.assign(new Error('EINVAL ' + file), { code: 'EINVAL' });
        const changed = store.get(file) !== text;
        store.set(file, text);
        if (changed) api.kernel.poll();
        return;
      }
      if (api.kernel && file === TZ + '/policy') {
        if (!(store.get(TZ + '/available_policies') || '').split(/\s+/).includes(text)) throw Object.assign(new Error('EINVAL ' + file), { code: 'EINVAL' });
        store.set(file, text);
        return;
      }
      store.set(file, text);
      if (api.kernel && file === HW + '/pwm1') api.kernel.fanState = pwmState(Number(text));
    },
    get(file) { return store.get(file); },
    setTemp(celsius) { store.set(TZ + '/temp', String(Math.round(celsius * 1000))); },
    // Set each temperature in turn and let the modelled kernel poll once.
    heat(temps) {
      for (const celsius of temps) {
        api.setTemp(celsius);
        api.kernel.poll();
      }
    },
  };
  if (store.has(TZ + '/mode')) attachKernel(api, store);
  made.push(api);
  return api;
}
const made = [];
test.afterEach(() => {
  const bad = made.splice(0).flatMap((sys) => sys.neverWritten);
  assert.deepEqual(bad, [], 'a thermal zone must never be written mode=disabled');
});

function pi5Files(overrides = {}) {
  return {
    '/sys/class/hwmon/hwmon0/name': 'cpu_thermal',
    [HW + '/name']: 'pwmfan',
    [HW + '/pwm1']: '0',
    [HW + '/pwm1_enable']: '1',
    [TZ + '/type']: 'cpu-thermal',
    [TZ + '/mode']: 'enabled',
    [TZ + '/policy']: 'step_wise',
    [TZ + '/available_policies']: 'step_wise ',
    [TZ + '/temp']: '35850',
    [TZ + '/cdev0/type']: 'pwm-fan',
    [TZ + '/cdev1/type']: 'pwm-fan',
    '/sys/class/thermal/cooling_device0/type': 'pwm-fan',
    ...overrides,
  };
}
// The 0.9 image: the kernel lists the user_space governor.
const userSpaceKernel = (overrides = {}) => pi5Files({ [TZ + '/available_policies']: 'step_wise user_space ', ...overrides });
// A gateway that already holds a manual speed.
const manualKernel = (overrides = {}) => userSpaceKernel({ [TZ + '/policy']: 'user_space', [HW + '/pwm1']: '75', ...overrides });

// A Pi 4 / no-fan gateway: hwmon exists but nothing is a pwmfan, no pwmchip2,
// and the CPU thermal zone has no pwm-fan cooling device.
function pi4Files() {
  return {
    '/sys/class/hwmon/hwmon0/name': 'cpu_thermal',
    [TZ + '/type']: 'cpu-thermal',
    [TZ + '/mode']: 'enabled',
    [TZ + '/policy']: 'step_wise',
    [TZ + '/temp']: '41000',
    '/sys/class/thermal/cooling_device0/type': 'thermal-cpufreq-0',
    [TZ + '/cdev0/type']: 'thermal-cpufreq-0',
  };
}

const writeLog = (sys) => sys.writes.map(([file, value]) => file.replace('/sys/class/', '') + '=' + value);
const writesSince = (sys, from) => writeLog({ writes: sys.writes.slice(from) });
const ZONE_POLICY = 'thermal/thermal_zone0/policy';
const ZONE_MODE = 'thermal/thermal_zone0/mode';
const PWM1 = 'hwmon/hwmon2/pwm1';
const PWM1_ENABLE = 'hwmon/hwmon2/pwm1_enable';

// Every test starts like a fresh Node-RED process. `armed` plays the first
// Persist Gateway Health tick on a gateway the kernel already controls, which is
// what clears the start-up restore.
test.beforeEach(() => { for (const profile of PROFILES) helperFor(profile).resetThermalSafetyState(); });
const armed = (h) => h.enforceThermalSafety(makeSysfs(pi5Files()), () => {});

// ---------------------------------------------------------------- discovery
test('findFanControl: Pi 5 pwmfan hwmon, raw pwmchip2 fallback, none', () => {
  assert.deepEqual(helper.findFanControl(makeSysfs(pi5Files())), { type: 'hwmon', path: HW });
  const rawOnly = makeSysfs({ '/sys/class/hwmon/hwmon0/name': 'cpu_thermal', '/sys/class/pwm/pwmchip2/export': '' });
  assert.deepEqual(helper.findFanControl(rawOnly), { type: 'pwm', path: '/sys/class/pwm/pwmchip2' });
  assert.equal(helper.findFanControl(makeSysfs(pi4Files())), null);
});

test('findFanControl: probe hooks see listing, successes and failures; warnProbe words them', () => {
  const sys = makeSysfs(pi5Files(), { readError: (f) => f === '/sys/class/hwmon/hwmon0/name' });
  const seen = { listed: [], ok: [], fail: [] };
  const found = helper.findFanControl(sys, {
    listed: (dirs) => seen.listed.push(dirs),
    ok: (p) => seen.ok.push(p),
    fail: (p, e) => seen.fail.push([p, e.code]),
  });
  assert.equal(found.path, HW);
  assert.deepEqual(seen.listed, [['hwmon0', 'hwmon2']]);
  assert.deepEqual(seen.fail, [['/sys/class/hwmon/hwmon0/name', 'EIO']]);
  assert.ok(seen.ok.includes('/sys/class/hwmon') && seen.ok.includes(HW + '/name'));

  const said = [];
  helper.findFanControl(makeSysfs({}), helper.warnProbe((m) => said.push(m), false));
  assert.ok(said.some((m) => m.startsWith('hwmon enumeration failed: ')), said.join('|'));
  assert.ok(said.some((m) => m.startsWith('pwmchip2 access check failed: ')), said.join('|'));
  const quiet = [];
  helper.findFanControl(makeSysfs({}), helper.warnProbe((m) => quiet.push(m), true));
  assert.deepEqual(quiet, [], 'an absent path is silent for the 60 s samplers');
  const loud = [];
  helper.findFanControl(makeSysfs(pi4Files(), { readError: () => true }), helper.warnProbe((m) => loud.push(m), true));
  assert.ok(loud.some((m) => m.startsWith('hwmon name read failed for hwmon0: ')), 'a real read failure is still said');
});

test('resolveThermalZone: binds by the pwm-fan cooling device; auto, manual and unknown are told apart', () => {
  const zone = helper.resolveThermalZone(makeSysfs(pi5Files()));
  assert.deepEqual({ path: zone.path, mode: zone.mode, policy: zone.policy, state: zone.state, manual: zone.manual, policies: zone.availablePolicies },
    { path: TZ, mode: 'enabled', policy: 'step_wise', state: 'auto', manual: false, policies: ['step_wise'] });
  assert.equal(helper.resolveThermalZone(makeSysfs(pi4Files())), null);
  assert.equal(helper.resolveThermalZone(makeSysfs({})).state, 'unknown');
  assert.equal(helper.resolveThermalZone(makeSysfs(pi5Files({ [TZ + '/mode']: 'disabled' }))).state, 'manual', 'a zone found disabled is still handed back');
  assert.equal(helper.resolveThermalZone(makeSysfs(manualKernel())).state, 'manual');
  assert.equal(helper.resolveThermalZone(makeSysfs(pi5Files(), { readError: (f) => f === TZ + '/mode' })).state, 'unknown');
  assert.equal(helper.resolveThermalZone(makeSysfs(pi5Files(), { readError: (f) => f === TZ + '/policy' })).state, 'unknown');
});

// ---------------------------------------------------------------- readFanState
test('readFanState: value, auto/manual control, unreadable value, unobservable control', () => {
  const sys = makeSysfs(pi5Files({ [HW + '/pwm1']: '75' }));
  assert.deepEqual(helper.readFanState(sys), { available: true, type: 'hwmon', value: 75, control: 'auto' });
  assert.equal(helper.readFanState(makeSysfs(manualKernel())).control, 'manual');
  const unreadable = makeSysfs(pi5Files(), { readError: (f) => f === HW + '/pwm1' });
  assert.deepEqual(helper.readFanState(unreadable), { available: true, type: 'hwmon', value: null, control: 'auto' });
  const blindZone = makeSysfs(pi5Files(), { readError: (f) => f === TZ + '/mode' });
  assert.equal(helper.readFanState(blindZone).control, null, 'an unreadable mode is reported as unobservable, never as auto');
  const unbound = makeSysfs({ '/sys/class/hwmon/hwmon2/name': 'pwmfan', [HW + '/pwm1']: '9' });
  assert.deepEqual(helper.readFanState(unbound), { available: true, type: 'hwmon', value: 9, control: null });
  assert.deepEqual(helper.readFanState(makeSysfs(pi4Files())), { available: false, type: null, value: null, control: null });
});

// ---------------------------------------------------------------- the model
test('model: the governor changes the fan only when a trip target changes; a pwm1 write does not tell it', () => {
  const sys = makeSysfs(pi5Files());
  sys.heat([40, 52, 62, 68, 76, 78]);
  assert.equal(sys.get(HW + '/pwm1'), '250', 'rising through every trip reaches the top cooling level');
  assert.deepEqual(sys.kernel.instances.map((i) => i.target), [1, 2, 3, 4]);
  // The live defect: a manual speed on a quiet board is stepped down on falling ticks, not held.
  const quiet = makeSysfs(pi5Files());
  quiet.heat([36, 36]);
  quiet.writeFileSync(HW + '/pwm1', '128');
  quiet.heat([36, 36]);
  assert.equal(quiet.get(HW + '/pwm1'), '128', 'stable ticks leave a written speed alone');
  quiet.heat([35.9]);
  assert.equal(quiet.get(HW + '/pwm1'), '75');
  quiet.heat([35.8]);
  assert.equal(quiet.get(HW + '/pwm1'), '0', 'two falling ticks take 128 to 0: this is the Pi 5 defect');
});

test('model: user_space leaves the speed alone and keeps the critical trip; a disabled zone would not', () => {
  const sys = makeSysfs(manualKernel());
  sys.heat([40, 60, 70]);
  assert.equal(sys.get(HW + '/pwm1'), '75', 'the user_space governor makes no cooling decision');
  sys.heat([111]);
  assert.equal(sys.kernel.shutdown, true, 'the zone is enabled, so the critical trip still acts');
  const off = makeSysfs(pi5Files({ [TZ + '/mode']: 'disabled' }));
  off.heat([111]);
  assert.equal(off.kernel.shutdown, false, 'which is exactly why this PR never writes mode=disabled');
});

// ---------------------------------------------------------------- manual speed
test('manual speed on the 0.9 kernel: policy user_space first, then pwm1_enable and pwm1; mode is never written', () => {
  const sys = makeSysfs(userSpaceKernel());
  const out = helper.applyFanSpeed(sys, 75);
  assert.deepEqual(writeLog(sys), [ZONE_POLICY + '=user_space', PWM1_ENABLE + '=1', PWM1 + '=75']);
  assert.equal(sys.get(TZ + '/mode'), 'enabled', 'the critical trip stays armed');
  assert.deepEqual(out, { speed: 75, applied_pwm: 75, fan_control_mode: 'manual' });
  sys.heat([36, 70, 71]);
  assert.equal(sys.get(HW + '/pwm1'), '75', 'the modelled kernel holds the manual speed');
});

test('a kernel without user_space refuses a manual speed (503, nothing written); Auto and telemetry still work', () => {
  const sys = makeSysfs(pi5Files());
  assert.throws(() => helper.applyFanSpeed(sys, 128),
    (e) => e.fanCode === 'manual_unsupported' && e.statusCode === 503 && /user_space thermal governor/.test(e.message));
  assert.equal(sys.writes.length, 0, 'a refusal on a kernel-controlled fan writes nothing');
  assert.equal(helper.readFanState(sys).control, 'auto');
  assert.deepEqual(helper.applyFanSpeed(sys, 0), { speed: 0, applied_pwm: 0, fan_control_mode: 'auto' });
  assert.equal(sys.writes.length, 0);
  // A zone found disabled (never written by this code) is handed back by the refusal too.
  const leftover = makeSysfs(pi5Files({ [TZ + '/mode']: 'disabled', [HW + '/pwm1']: '128' }));
  assert.throws(() => helper.applyFanSpeed(leftover, 75), (e) => e.fanCode === 'manual_unsupported');
  assert.deepEqual(writeLog(leftover), [PWM1 + '=0', ZONE_MODE + '=enabled']);
  assert.equal(leftover.get(TZ + '/mode'), 'enabled');
});

test('Auto while the kernel already controls the fan writes nothing, even on a hot board', () => {
  const sys = makeSysfs(userSpaceKernel());
  sys.heat([40, 52, 62, 68, 76, 78]);
  const out = helper.applyFanSpeed(sys, 0);
  assert.equal(sys.writes.length, 0, 'no pwm1 write: the governor would not write it again');
  assert.deepEqual(out, { speed: 0, applied_pwm: 250, fan_control_mode: 'auto' });
  sys.heat([79, 80]);
  assert.equal(sys.get(HW + '/pwm1'), '250');
  // The write this replaces: pwm1=0 on a settled hot board leaves the fan off up to the critical trip.
  const old = makeSysfs(userSpaceKernel());
  old.heat([40, 52, 62, 68, 76, 78]);
  old.writeFileSync(HW + '/pwm1', '0');
  old.heat([79, 80, 81, 90]);
  assert.equal(old.get(HW + '/pwm1'), '0', 'control: the model reproduces the unbounded-off defect');
});

test('manual to Auto: pwm1 first (0 only when the CPU is known to be below 45 C, else 255), then the policy', () => {
  assert.equal(helper.FAN_IDLE_C, 45);
  const cool = makeSysfs(userSpaceKernel());
  helper.applyFanSpeed(cool, 75);
  const from = cool.writes.length;
  const out = helper.applyFanSpeed(cool, 0);
  assert.deepEqual(writesSince(cool, from), [PWM1 + '=0', ZONE_POLICY + '=step_wise']);
  assert.deepEqual(out, { speed: 0, applied_pwm: 0, fan_control_mode: 'auto' });

  const edge = makeSysfs(manualKernel({ [TZ + '/temp']: '45000' }));
  helper.applyFanSpeed(edge, 0);
  assert.deepEqual(writeLog(edge), [PWM1 + '=255', ZONE_POLICY + '=step_wise'], '45.0 C is warm');

  const warm = makeSysfs(userSpaceKernel());
  warm.heat([40, 52, 62]);
  helper.applyFanSpeed(warm, 75);
  const warmFrom = warm.writes.length;
  helper.applyFanSpeed(warm, 0);
  assert.deepEqual(writesSince(warm, warmFrom), [PWM1 + '=255', ZONE_POLICY + '=step_wise']);
  // The governor holds its old targets and converges from above: never below what the temperature needs.
  for (const t of [62, 62, 61.9, 61.8, 61.9, 62, 61.9, 61.8]) {
    warm.heat([t]);
    assert.ok(Number(warm.get(HW + '/pwm1')) >= levelFor(t), `${t} C: fan ${warm.get(HW + '/pwm1')} below ${levelFor(t)}`);
  }
  assert.equal(warm.get(HW + '/pwm1'), '125');

  const blind = makeSysfs(manualKernel(), { readError: (f) => f === TZ + '/temp' });
  helper.applyFanSpeed(blind, 0);
  assert.deepEqual(writeLog(blind), [PWM1 + '=255', ZONE_POLICY + '=step_wise'], 'an unreadable temperature is not cool');
});

test('speed is clamped to 0-255 and rounded; a non-number is refused before any write', () => {
  const sys = makeSysfs(userSpaceKernel());
  assert.equal(helper.applyFanSpeed(sys, 300.4).speed, 255);
  assert.equal(helper.applyFanSpeed(sys, 0.4).speed, 0);
  assert.equal(helper.applyFanSpeed(sys, -9).speed, 0);
  const none = makeSysfs(userSpaceKernel());
  assert.throws(() => helper.applyFanSpeed(none, NaN), /speed must be a number/);
  assert.equal(none.writes.length, 0);
});

// ---------------------------------------------------------------- failures
test('a failed write after the takeover hands the zone back and reports write_failed', () => {
  for (const failing of ['pwm1', 'pwm1_enable']) {
    const sys = makeSysfs(userSpaceKernel(), { failWrite: (f) => f.endsWith('/' + failing) });
    assert.throws(() => helper.applyFanSpeed(sys, 128), (e) => e.fanCode === 'write_failed' && e.statusCode === 503);
    assert.equal(sys.get(TZ + '/policy'), 'step_wise', failing + ': policy restored');
    assert.equal(sys.get(TZ + '/mode'), 'enabled');
    assert.equal(helper.readFanState(sys).control, 'auto');
  }
});

test('a failed policy write leaves nothing taken: no pwm1_enable, policy still step_wise', () => {
  const sys = makeSysfs(userSpaceKernel(), { failWrite: (f, v) => f === TZ + '/policy' && v === 'user_space' });
  assert.throws(() => helper.applyFanSpeed(sys, 128), (e) => e.fanCode === 'write_failed');
  assert.ok(!writeLog(sys).includes(PWM1_ENABLE + '=1'), 'no pwm1_enable after a failed takeover');
  assert.equal(sys.get(TZ + '/policy'), 'step_wise');
  assert.equal(helper.readFanState(sys).control, 'auto');
});

test('the rollback goes through the retained zone path, so a lookup that finds nothing cannot cancel it', () => {
  let hidden = false;
  const sys = makeSysfs(userSpaceKernel(), {
    failWrite: (f) => { if (f.endsWith('/pwm1')) { hidden = true; return true; } return false; },
    readdirError: (dir) => hidden && dir === '/sys/class/thermal',
  });
  assert.throws(() => helper.applyFanSpeed(sys, 128), (e) => e.fanCode === 'write_failed');
  assert.equal(helper.resolveThermalZone(sys).state, 'unknown');
  assert.equal(sys.get(TZ + '/policy'), 'step_wise', 'the retained path still got the rollback');
});

test('a hand-back that fails is restore_failed with the original failure on cause, and the next tick retries even when cool', () => {
  armed(helper); // the start-up restore is spent, so only the failed hand-back can force the retry below
  let broken = true;
  const sys = makeSysfs(userSpaceKernel(), { failWrite: (f, v) => f.endsWith('/pwm1') || (broken && f === TZ + '/policy' && v === 'step_wise') });
  assert.throws(() => helper.applyFanSpeed(sys, 128), (e) => e.fanCode === 'restore_failed' && e.statusCode === 500 && /EIO write .*pwm1/.test(e.cause && e.cause.message));
  assert.equal(sys.get(TZ + '/policy'), 'user_space', 'the zone really is still out of kernel control');
  assert.equal(helper.readFanState(sys).control, 'manual');
  const said = [];
  assert.equal(helper.enforceThermalSafety(sys, (m) => said.push(m)).action, 'restore_failed', 'cool, still retried');
  assert.match(said[0], /^Thermal safety override FAILED: /);
  broken = false;
  assert.equal(helper.enforceThermalSafety(sys, (m) => said.push(m)).action, 'restored');
  assert.equal(sys.get(TZ + '/policy'), 'step_wise');
});

test('a failed restore write is never reported as restored, whatever the readback shows', () => {
  // The write fails and the policy cannot be read back.
  const blindRead = makeSysfs(manualKernel(), { failWrite: (f, v) => f === TZ + '/policy' && v === 'step_wise' });
  assert.throws(() => helper.applyFanSpeed(blindRead, 0), (e) => e.fanCode === 'restore_failed' && /policy: EIO write/.test(e.message));
  // The write "succeeds" but the kernel did not take it.
  const stuck = makeSysfs(manualKernel(), { ignoreWrite: (f) => f === TZ + '/policy' });
  assert.throws(() => helper.applyFanSpeed(stuck, 0), (e) => e.fanCode === 'restore_failed' && /policy still user_space/.test(e.message));
  // Every write succeeds but mode cannot be read back: unconfirmed is a failure.
  const unconfirmed = makeSysfs(manualKernel(), { readError: (f) => f === TZ + '/mode' });
  assert.throws(() => helper.applyFanSpeed(unconfirmed, 0), (e) => e.fanCode === 'restore_failed' && /mode reads unreadable/.test(e.message));
  // A write that fails while the readback looks fine is still a failure.
  const looksFine = makeSysfs(manualKernel({ [TZ + '/policy']: 'step_wise', [TZ + '/mode']: 'disabled' }), {
    failWrite(file, value) {
      if (file !== TZ + '/mode') return false;
      looksFine.store.set(file, value);
      return true;
    },
  });
  assert.throws(() => helper.applyFanSpeed(looksFine, 0), (e) => e.fanCode === 'restore_failed' && /mode: .*write/.test(e.message));
  assert.equal(looksFine.get(TZ + '/mode'), 'enabled');
});

test('speed 0 with a failing pwm1 write still hands the zone back, then reports write_failed', () => {
  let failing = false;
  const sys = makeSysfs(userSpaceKernel(), { failWrite: (f) => failing && f.endsWith('/pwm1') });
  helper.applyFanSpeed(sys, 75);
  failing = true;
  assert.throws(() => helper.applyFanSpeed(sys, 0), (e) => e.fanCode === 'write_failed');
  assert.equal(sys.get(TZ + '/policy'), 'step_wise');
});

// ---------------------------------------------------------------- 75 C boundary
test('a manual speed is refused at 75.0 C and above or when the temperature cannot be read; Max is allowed at 72 C', () => {
  for (const temp of ['75000', '80000', '90000']) {
    const sys = makeSysfs(userSpaceKernel({ [TZ + '/temp']: temp }));
    assert.throws(() => helper.applyFanSpeed(sys, 75), (e) => e.fanCode === 'thermal_limit' && e.statusCode === 409, temp);
    assert.equal(sys.writes.length, 0, temp + ': kernel control untouched');
  }
  const justBelow = makeSysfs(userSpaceKernel({ [TZ + '/temp']: '74900' }));
  assert.equal(helper.applyFanSpeed(justBelow, 75).fan_control_mode, 'manual');
  const max = makeSysfs(userSpaceKernel({ [TZ + '/temp']: '72000' }));
  assert.deepEqual(helper.applyFanSpeed(max, 255), { speed: 255, applied_pwm: 255, fan_control_mode: 'manual' });
  const unreadable = makeSysfs(userSpaceKernel(), { readError: (f) => f === TZ + '/temp' });
  assert.throws(() => helper.applyFanSpeed(unreadable, 75), (e) => e.fanCode === 'thermal_limit');
  assert.equal(unreadable.writes.length, 0);
  const hotWhileManual = makeSysfs(manualKernel({ [TZ + '/temp']: '76000' }));
  assert.throws(() => helper.applyFanSpeed(hotWhileManual, 128), (e) => e.fanCode === 'thermal_limit');
  assert.deepEqual(writeLog(hotWhileManual), [PWM1 + '=255', ZONE_POLICY + '=step_wise'], 'a refusal while manual also hands the zone back');
});

// ---------------------------------------------------------------- raw PWM
test('raw PWM fallback keeps the inverted duty cycle and reports no kernel control mode', () => {
  const sys = makeSysfs({ '/sys/class/hwmon/hwmon0/name': 'cpu_thermal', '/sys/class/pwm/pwmchip2/export': '' });
  const warnings = [];
  const out = helper.applyFanSpeed(sys, 128, { warn: (m) => warnings.push(m) });
  const chan = '/sys/class/pwm/pwmchip2/pwm3';
  assert.deepEqual(sys.writes, [
    ['/sys/class/pwm/pwmchip2/export', '3'],
    [chan + '/enable', '0'],
    [chan + '/period', '41566'],
    [chan + '/duty_cycle', String(Math.round((1 - 128 / 255) * 41566))],
    [chan + '/enable', '1'],
  ]);
  assert.equal(out.fan_control_mode, null);
  assert.ok(warnings.some((m) => m.startsWith('PWM period read failed: ')), 'a missing period read is said, not swallowed');
});

test('raw PWM: a failing duty write is write_failed and the zone logic is not involved', () => {
  const sys = makeSysfs({ '/sys/class/pwm/pwmchip2/export': '', '/sys/class/pwm/pwmchip2/pwm3/period': '41566' },
    { failWrite: (f) => f.endsWith('/duty_cycle') });
  assert.throws(() => helper.applyFanSpeed(sys, 10), (e) => e.fanCode === 'write_failed');
});

// ---------------------------------------------------------------- safety tick
test('enforceThermalSafety: a manual fan is restored at 75.0 C and above, with pwm1=255 first, and not at 74.9 C', () => {
  assert.equal(helper.FAN_RESTORE_C, 75);
  armed(helper);
  const below = makeSysfs(manualKernel({ [TZ + '/temp']: '74900' }));
  assert.deepEqual(helper.enforceThermalSafety(below, () => assert.fail('no warning below the threshold')), { action: 'none', tempC: 74.9 });
  assert.equal(below.writes.length, 0);
  for (const temp of ['75000', '75100', '101000']) {
    const sys = makeSysfs(manualKernel({ [TZ + '/temp']: temp }));
    const said = [];
    const out = helper.enforceThermalSafety(sys, (m) => said.push(m));
    assert.equal(out.action, 'restored', temp);
    assert.deepEqual(writeLog(sys), [PWM1 + '=255', ZONE_POLICY + '=step_wise'], temp);
    assert.equal(said.length, 1);
    assert.match(said[0], /^Thermal safety override: CPU at \d+\.\d C \(>= 75 C\); kernel thermal control restored/);
    assert.equal(sys.get(HW + '/pwm1'), '255');
  }
});

test('enforceThermalSafety: the restore at 76 C does not depend on the governor having a fresh target', () => {
  const scenario = () => {
    const sys = makeSysfs(userSpaceKernel());
    sys.heat([40, 50.5, 60.5, 68]);
    helper.applyFanSpeed(sys, 75);
    sys.heat([72, 76, 76]);
    return sys;
  };
  // Policy-only restore, as the first candidate did: the governor kept its stale target
  // (trip 4 never saw a rising tick) and left the fan at the manual speed.
  const policyOnly = scenario();
  policyOnly.writeFileSync(TZ + '/policy', 'step_wise');
  policyOnly.heat([76, 76, 76]);
  assert.equal(policyOnly.get(HW + '/pwm1'), '75', 'control: the model shows the stale-target hazard');
  const sys = scenario();
  armed(helper);
  assert.equal(helper.enforceThermalSafety(sys, () => {}).action, 'restored');
  sys.heat([76, 76, 76]);
  assert.equal(sys.get(HW + '/pwm1'), '255');
  sys.heat([77]);
  assert.equal(sys.get(HW + '/pwm1'), '255', 'state 4 already active, no driver write');
  sys.heat([69]);
  assert.equal(sys.get(HW + '/pwm1'), '175', 'a transition to state 3 changes PWM');
});

test('enforceThermalSafety: an unreadable temperature restores too; a failed pwm1 write does not stop the zone restore', () => {
  armed(helper);
  const blind = makeSysfs(manualKernel(), { readError: (f) => f === TZ + '/temp' });
  const said = [];
  assert.equal(helper.enforceThermalSafety(blind, (m) => said.push(m)).action, 'restored');
  assert.match(said[0], /CPU temperature unreadable/);
  assert.deepEqual(writeLog(blind), [PWM1 + '=255', ZONE_POLICY + '=step_wise']);
  const noPwm = makeSysfs(manualKernel({ [TZ + '/temp']: '90000' }), { failWrite: (f) => f.endsWith('/pwm1') });
  const pwmWarnings = [];
  assert.equal(helper.enforceThermalSafety(noPwm, (m) => pwmWarnings.push(m)).action, 'restored');
  assert.ok(pwmWarnings.some((m) => m.includes('Thermal safety PWM hand-back failed:')));
  assert.equal(noPwm.get(TZ + '/policy'), 'step_wise');
});

test('enforceThermalSafety: the first tick of a process hands a manual speed back at any temperature, once', () => {
  const cool = makeSysfs(manualKernel({ [TZ + '/temp']: '40000' }));
  const said = [];
  assert.equal(helper.enforceThermalSafety(cool, (m) => said.push(m)).action, 'restored');
  assert.deepEqual(writeLog(cool), [PWM1 + '=0', ZONE_POLICY + '=step_wise']);
  assert.match(said[0], /^Thermal safety override: manual fan speed carried over a Node-RED start/);
  // Spent: a later manual speed on a cool board is left alone.
  const later = makeSysfs(manualKernel({ [TZ + '/temp']: '60000' }));
  assert.deepEqual(helper.enforceThermalSafety(later, () => assert.fail('quiet')), { action: 'none', tempC: 60 });
  assert.equal(later.writes.length, 0);

  helper.resetThermalSafetyState();
  const warm = makeSysfs(manualKernel({ [TZ + '/temp']: '60000' }));
  assert.equal(helper.enforceThermalSafety(warm, () => {}).action, 'restored');
  assert.deepEqual(writeLog(warm), [PWM1 + '=255', ZONE_POLICY + '=step_wise']);

  // A speed the operator sets before the first tick is not cancelled by it.
  helper.resetThermalSafetyState();
  const fresh = makeSysfs(userSpaceKernel());
  helper.applyFanSpeed(fresh, 75);
  const before = fresh.writes.length;
  assert.equal(helper.enforceThermalSafety(fresh, () => assert.fail('quiet')).action, 'none');
  assert.equal(fresh.writes.length, before);
});

test('enforceThermalSafety: an unreadable control state is unsafe and observable, not "no action"', () => {
  armed(helper);
  const blindMode = makeSysfs(pi5Files({ [TZ + '/temp']: '40000' }), { readError: (f) => f === TZ + '/mode' });
  const said = [];
  const out = helper.enforceThermalSafety(blindMode, (m) => said.push(m));
  assert.equal(out.action, 'restore_failed', 'the restore was attempted and could not be confirmed');
  assert.match(said[0], /^Thermal safety override FAILED: thermal control state unreadable/);
  assert.ok(writeLog(blindMode).includes(ZONE_MODE + '=enabled'), 'the restore write was attempted');
  assert.equal(helper.readFanState(blindMode).control, null);

  let blind = true;
  const hot = makeSysfs(pi5Files({ [TZ + '/temp']: '90000' }), { readError: (f) => blind && f === TZ + '/policy' });
  const hotSaid = [];
  assert.equal(helper.enforceThermalSafety(hot, (m) => hotSaid.push(m)).action, 'restore_failed');
  assert.match(hotSaid[0], /^Thermal safety override FAILED: CPU at 90\.0 C/);
  assert.deepEqual(writeLog(hot), [PWM1 + '=255', ZONE_POLICY + '=step_wise']);
  blind = false;
  assert.equal(helper.enforceThermalSafety(hot, () => {}).action, 'none', 'readable and affirmatively auto again');
});

test('enforceThermalSafety: automatic control and a gateway without the fan are untouched, with zero writes', () => {
  const auto = makeSysfs(pi5Files({ [TZ + '/temp']: '99000' }));
  assert.deepEqual(helper.enforceThermalSafety(auto, () => assert.fail('quiet')), { action: 'none' });
  assert.equal(auto.writes.length, 0);
  const pi4 = makeSysfs(pi4Files());
  assert.deepEqual(helper.enforceThermalSafety(pi4, () => assert.fail('quiet')), { action: 'none' });
  assert.equal(pi4.writes.length, 0);
});

test('enforceThermalSafety never throws: a restore that cannot be written is reported loudly and retried on the next tick', () => {
  armed(helper);
  let broken = true;
  const sys = makeSysfs(manualKernel({ [TZ + '/temp']: '90000' }), { failWrite: () => broken });
  const said = [];
  const out = helper.enforceThermalSafety(sys, (m) => said.push(m));
  assert.equal(out.action, 'restore_failed');
  assert.match(said[0], /^Thermal safety override FAILED: CPU at 90\.0 C/);
  assert.equal(sys.get(TZ + '/policy'), 'user_space');
  broken = false;
  assert.equal(helper.enforceThermalSafety(sys, () => {}).action, 'restored');
  const hostile = { readdirSync() { throw new Error('boom'); } };
  assert.deepEqual(helper.enforceThermalSafety(hostile, () => {}), { action: 'restore_failed' });
});

// ---------------------------------------------------------------- Pi 4
test('Pi 4 / no fan: nothing is found, nothing is written, SET_FAN style calls fail with no_fan', () => {
  const sys = makeSysfs(pi4Files());
  assert.equal(helper.findFanControl(sys), null);
  assert.equal(helper.readFanState(sys).available, false);
  assert.throws(() => helper.applyFanSpeed(sys, 128), (e) => e.fanCode === 'no_fan' && e.statusCode === 503 && /fan hardware not found/.test(e.message));
  assert.throws(() => helper.applyFanSpeed(sys, 0), (e) => e.fanCode === 'no_fan');
  assert.equal(helper.enforceThermalSafety(sys, () => {}).action, 'none');
  assert.equal(sys.writes.length, 0, 'zero sysfs writes of any kind');
});

test('the Pi 4 image ships without the pwm-fan driver and the Pi 5 image carries the user_space governor', () => {
  const pi4Config = fs.readFileSync(path.join(REPO, 'conf/full_raspberrypi_bcm27xx_bcm2709/.config'), 'utf8');
  assert.match(pi4Config, /^# CONFIG_PACKAGE_kmod-hwmon-pwmfan is not set$/m);
  const pi5Kernel = fs.readFileSync(path.join(REPO, 'openwrt/target/linux/bcm27xx/bcm2712/config-6.6'), 'utf8');
  assert.match(pi5Kernel, /^CONFIG_THERMAL_GOV_USER_SPACE=y$/m);
  const pi5Lines = pi5Kernel.split('\n').filter((l) => /^CONFIG_THERMAL_GOV_/.test(l));
  assert.deepEqual(pi5Lines, [...pi5Lines].sort(), 'the governor options stay in sorted order');
});

// ---------------------------------------------------------------- node level
function token(secret) {
  const body = Buffer.from(JSON.stringify({ userId: 1, username: 'grower', exp: Date.now() + 60000 })).toString('base64url');
  return 'Bearer ' + body + '.' + crypto.createHmac('sha256', secret).update(body).digest('base64url');
}

function runNode(profile, id, { msg = {}, env = {}, fsImpl, libs = {}, osiLib }) {
  const node = flowsFor(profile).find((n) => n.id === id);
  assert.ok(node, id);
  const warnings = [];
  const errors = [];
  const store = new Map();
  const deps = {
    msg,
    env: { get: (k) => env[k] },
    global: { get: (k) => (k === 'fs' ? fsImpl : k === 'os' ? { loadavg: () => [0, 0, 0], totalmem: () => 1048576, freemem: () => 524288, cpus: () => [{}] } : undefined) },
    node: { warn: (m) => warnings.push(String(m)), error: (m) => errors.push(String(m)), status() {} },
    context: { get: (k) => store.get(k), set: (k, v) => store.set(k, v) },
    crypto,
    osiLib: osiLib || { require: (name) => (name === 'health-helper' ? { ok: true, value: helperFor(profile) } : { ok: false, error: 'unexpected ' + name }) },
    osiHealth: helperFor(profile),
    ...libs,
  };
  const names = Object.keys(deps);
  const result = new Function(...names, node.func)(...names.map((k) => deps[k]));
  return Promise.resolve(result).then((value) => ({ value, warnings, errors, msg }));
}

for (const profile of PROFILES) {
  test(`${profile}: Fan Control node: manual speed, auto, refusals and no-fan answers`, async () => {
    const secret = 'fan-test-secret';
    const request = (body, sys) => runNode(profile, 'sys-fan-fn', {
      msg: { req: { headers: { authorization: token(secret) }, body } },
      env: { AUTH_TOKEN_SECRET: secret },
      fsImpl: sys,
    });

    const manual = makeSysfs(userSpaceKernel());
    const set = await request({ speed: 128 }, manual);
    assert.equal(set.value.statusCode, 200);
    assert.deepEqual(set.value.payload, { speed: 128, success: true, fan_value: 128, fan_control_mode: 'manual', requested_by: 'grower' });
    assert.equal(manual.get(TZ + '/policy'), 'user_space');
    assert.equal(manual.get(TZ + '/mode'), 'enabled');

    const auto = await request({ speed: 0 }, manual);
    assert.equal(auto.value.statusCode, 200);
    assert.equal(auto.value.payload.fan_control_mode, 'auto');
    assert.equal(manual.get(TZ + '/policy'), 'step_wise');
    const again = manual.writes.length;
    await request({ speed: 0 }, manual);
    assert.equal(manual.writes.length, again, 'Auto on an automatic fan writes nothing');

    const max = makeSysfs(userSpaceKernel({ [TZ + '/temp']: '72000' }));
    assert.equal((await request({ speed: 255 }, max)).value.statusCode, 200, 'Max is allowed at 72 C');

    const hot = makeSysfs(userSpaceKernel({ [TZ + '/temp']: '76000' }));
    const refused = await request({ speed: 128 }, hot);
    assert.equal(refused.value.statusCode, 409);
    assert.match(refused.value.payload.error, /kernel thermal control retained/);
    assert.equal(hot.writes.length, 0);

    const legacy = makeSysfs(pi5Files());
    const unsupported = await request({ speed: 128 }, legacy);
    assert.equal(unsupported.value.statusCode, 503);
    assert.match(unsupported.value.payload.error, /user_space thermal governor/, 'the operator is told why, not "not available on this device"');
    assert.equal(legacy.writes.length, 0);
    assert.equal((await request({ speed: 0 }, legacy)).value.statusCode, 200, 'Auto works on the legacy kernel');

    const broken = makeSysfs(userSpaceKernel(), { failWrite: (f, v) => f.endsWith('/pwm1') || (f === TZ + '/policy' && v === 'step_wise') });
    const stuck = await request({ speed: 128 }, broken);
    assert.equal(stuck.value.statusCode, 500, 'a rollback that failed is not reported as a plain unavailable fan');
    assert.match(stuck.value.payload.error, /could not be restored/);

    const pi4 = makeSysfs(pi4Files());
    const none = await request({ speed: 128 }, pi4);
    assert.equal(none.value.statusCode, 503);
    assert.equal(none.value.payload.error, 'Fan control not available on this device');
    assert.equal(pi4.writes.length, 0);

    const bad = await request({ speed: 'fast' }, makeSysfs(pi5Files()));
    assert.equal(bad.value.statusCode, 400);

    const noHelper = await runNode(profile, 'sys-fan-fn', {
      msg: { req: { headers: { authorization: token(secret) }, body: { speed: 50 } } },
      env: { AUTH_TOKEN_SECRET: secret },
      fsImpl: makeSysfs(pi5Files()),
      osiLib: { require: () => ({ ok: false, error: 'quarantined' }) },
    });
    assert.equal(noHelper.value.statusCode, 503);
    assert.ok(noHelper.errors.some((m) => /health helper unavailable/.test(m)), 'a missing helper is said, not silent');
  });

  test(`${profile}: System Stats reports the fan and its control mode; a Pi 4 reports none`, async () => {
    const pi5 = makeSysfs(manualKernel({ [HW + '/pwm1']: '75' }), {});
    pi5.store.set('/sys/class/thermal/thermal_zone0/temp', '42500');
    const stats = await runNode(profile, 'sys-stats-fn', { fsImpl: pi5 });
    assert.equal(stats.msg.statusCode, 200);
    assert.deepEqual(
      [stats.msg.payload.fan_available, stats.msg.payload.fan_mode, stats.msg.payload.fan_value, stats.msg.payload.fan_max, stats.msg.payload.fan_control_mode],
      [true, 'pwm', 75, 255, 'manual']);
    assert.equal(pi5.writes.length, 0, 'reading stats never writes');
    const blind = makeSysfs(manualKernel(), { readError: (file) => file === HW + '/pwm1' });
    const missing = (await runNode(profile, 'sys-stats-fn', { fsImpl: blind })).msg.payload;
    assert.deepEqual([missing.fan_available, missing.fan_control_mode, missing.fan_value], [true, 'manual', null]);

    const pi4 = makeSysfs(pi4Files());
    const none = await runNode(profile, 'sys-stats-fn', { fsImpl: pi4 });
    assert.deepEqual(
      [none.msg.payload.fan_available, none.msg.payload.fan_mode, none.msg.payload.fan_value, none.msg.payload.fan_max, none.msg.payload.fan_control_mode],
      [false, 'none', null, null, null]);
    assert.equal(pi4.writes.length, 0);

    const noHelper = await runNode(profile, 'sys-stats-fn', { fsImpl: pi5, osiLib: { require: () => ({ ok: false, error: 'quarantined' }) } });
    assert.equal(noHelper.msg.statusCode, 200, 'a missing fan helper never takes the stats endpoint down');
    assert.equal(noHelper.msg.payload.fan_available, false);
    assert.ok(noHelper.warnings.some((m) => /health helper unavailable/.test(m)));
  });

  test(`${profile}: Build Heartbeat reads the fan through the helper; Pi 4 and an unreadable value stay unavailable`, async () => {
    const heartbeat = async (sys) => {
      const out = await runNode(profile, '062a0f9bf66d9789', { env: { DEVICE_EUI: '0016C001F1000001' }, fsImpl: sys });
      return JSON.parse(out.value.payload);
    };
    const pi5 = makeSysfs(pi5Files({ [HW + '/pwm1']: '125' }));
    const on = await heartbeat(pi5);
    assert.deepEqual([on.fan_available, on.fan_value], [true, 125]);
    assert.equal(pi5.writes.length, 0);
    const off = await heartbeat(makeSysfs(pi4Files()));
    assert.deepEqual([off.fan_available, off.fan_value], [false, null]);
    const blind = await heartbeat(makeSysfs(pi5Files(), { readError: (f) => f === HW + '/pwm1' }));
    assert.deepEqual([blind.fan_available, blind.fan_value], [false, null]);
  });

  test(`${profile}: Persist Gateway Health restores a hot manual fan before any database work, and is a no-op on a Pi 4`, async () => {
    const rows = [];
    const osiDb = { Database: function Database() {
      this.run = (sql, params, cb) => { rows.push(params); cb(null); };
      this.close = (cb) => cb();
    } };
    const tick = (sys) => runNode(profile, 'gateway-health-persist-fn', { env: { DEVICE_EUI: '0016C001F1000001' }, fsImpl: sys, libs: { osiDb } });

    const hot = makeSysfs(manualKernel({ [HW + '/pwm1']: '128', [TZ + '/temp']: '76000' }));
    const hotOut = await tick(hot);
    assert.equal(hot.get(TZ + '/policy'), 'step_wise');
    assert.ok(hotOut.warnings.some((m) => /^Thermal safety override: CPU at 76\.0 C/.test(m)));
    assert.equal(rows.at(-1)[7], 255, 'the sample records the fan value after the restore');

    const cool = makeSysfs(manualKernel({ [HW + '/pwm1']: '128', [TZ + '/temp']: '60000' }));
    await tick(cool);
    assert.equal(cool.get(TZ + '/policy'), 'user_space', 'after the first tick a cool manual fan is left alone');

    const pi4 = makeSysfs(pi4Files());
    const before = rows.length;
    const out = await tick(pi4);
    assert.equal(pi4.writes.length, 0);
    assert.equal(rows.length, before + 1);
    assert.equal(rows.at(-1)[7], null);
    assert.ok(!out.warnings.some((m) => /Thermal safety|fan/i.test(m)), 'no fan noise on a Pi 4: ' + out.warnings.join('|'));

    const noHelper = await runNode(profile, 'gateway-health-persist-fn', {
      env: { DEVICE_EUI: '0016C001F1000001' }, fsImpl: hot, libs: { osiDb }, osiLib: { require: () => ({ ok: false, error: 'quarantined' }) },
    });
    assert.ok(noHelper.warnings.some((m) => /thermal safety and fan sample skipped/.test(m)), 'a missing helper is said every tick');
  });

  test(`${profile}: the first Persist Gateway Health tick after a Node-RED start hands a cool manual fan back`, async () => {
    const osiDb = { Database: function Database() {
      this.run = (sql, params, cb) => cb(null);
      this.close = (cb) => cb();
    } };
    const tick = (sys) => runNode(profile, 'gateway-health-persist-fn', { env: { DEVICE_EUI: '0016C001F1000001' }, fsImpl: sys, libs: { osiDb } });
    const cool = makeSysfs(manualKernel({ [TZ + '/temp']: '40000' }));
    const first = await tick(cool);
    assert.equal(cool.get(TZ + '/policy'), 'step_wise');
    assert.deepEqual(writeLog(cool), [PWM1 + '=0', ZONE_POLICY + '=step_wise']);
    assert.ok(first.warnings.some((m) => /^Thermal safety override: manual fan speed carried over a Node-RED start/.test(m)));
    const next = makeSysfs(manualKernel({ [TZ + '/temp']: '40000' }));
    await tick(next);
    assert.equal(next.get(TZ + '/policy'), 'user_space', 'only the first tick forces it');
  });

  const send = (route, speed, sys) => {
    const warnings = [];
    const out = route(
      { _msgid: 'm1' },
      { commandId: 'c1', eventUuid: 'e1', aggregateType: 'device', aggregateKey: 'k', speed },
      sys, warnings);
    return { ack: JSON.parse(out[2].payload), warnings };
  };
  const healthLib = (profile) => ({ require: (name) => (name === 'health-helper' ? { ok: true, value: helperFor(profile) } : { ok: false, error: 'x' }) });

  test(`${profile}: SET_FAN command: manual, auto, refusals and Pi 4 failure all reach the cloud acknowledgement`, () => {
    const { routeNonValveCommand } = require(path.join(shareDir(profile), 'node-red/osi-command-ingress/command-routing.js'));
    const route = (msg, cmd, sys, warnings) => routeNonValveCommand(msg, {
      cmd,
      commandType: 'SET_FAN',
      piEui: '0016C001F1000001',
      env: { get: () => undefined },
      global: { get: (k) => (k === 'fs' ? sys : undefined) },
      node: { warn: (m) => warnings.push(m) },
      setTimeout,
      osiLib: healthLib(profile),
    });
    const sys = makeSysfs(userSpaceKernel());
    assert.equal(send(route, 128, sys).ack.result, 'SUCCESS');
    assert.deepEqual(writeLog(sys), [ZONE_POLICY + '=user_space', PWM1_ENABLE + '=1', PWM1 + '=128']);
    assert.equal(send(route, 0, sys).ack.result, 'SUCCESS');
    assert.equal(sys.get(TZ + '/policy'), 'step_wise');

    const hot = makeSysfs(userSpaceKernel({ [TZ + '/temp']: '76000' }));
    const refused = send(route, 200, hot).ack;
    assert.equal(refused.result, 'FAILED');
    assert.match(refused.error, /kernel thermal control retained/);
    assert.equal(hot.writes.length, 0);

    const legacy = makeSysfs(pi5Files());
    const unsupported = send(route, 128, legacy).ack;
    assert.equal(unsupported.result, 'FAILED');
    assert.match(unsupported.error, /user_space thermal governor/);
    assert.equal(legacy.writes.length, 0);

    const pi4 = makeSysfs(pi4Files());
    const none = send(route, 128, pi4).ack;
    assert.deepEqual([none.result, none.error], ['FAILED', 'fan hardware not found']);
    assert.equal(pi4.writes.length, 0);

    const noHelper = routeNonValveCommand({ _msgid: 'm2' }, {
      cmd: { commandId: 'c2', speed: 10 }, commandType: 'SET_FAN', piEui: 'E', env: { get: () => undefined },
      global: { get: () => makeSysfs(pi5Files()) }, node: { warn() {} }, setTimeout,
      osiLib: { require: () => ({ ok: false, error: 'quarantined' }) },
    });
    assert.match(JSON.parse(noHelper[2].payload).error, /fan helper unavailable: quarantined/);
  });

  test(`${profile}: SET_FAN through the generated osi-lib fallback (osiLib.invokeCommandIngress routeCommand)`, () => {
    const lib = require(path.join(shareDir(profile), 'node-red/osi-lib'));
    assert.equal(typeof lib.invokeCommandIngress, 'function');
    const route = (msg, cmd, sys, warnings) => lib.invokeCommandIngress('routeCommand',
      { _msgid: msg._msgid, payload: JSON.stringify({ commandType: 'SET_FAN', ...cmd }) },
      { env: { get: () => undefined }, global: { get: (k) => (k === 'fs' ? sys : undefined) }, node: { warn: (m) => warnings.push(m) }, Date, Buffer, setTimeout, osiLib: healthLib(profile) });
    const sys = makeSysfs(userSpaceKernel());
    assert.equal(send(route, 128, sys).ack.result, 'SUCCESS');
    assert.deepEqual(writeLog(sys), [ZONE_POLICY + '=user_space', PWM1_ENABLE + '=1', PWM1 + '=128']);
    const hot = makeSysfs(userSpaceKernel({ [TZ + '/temp']: '76000' }));
    const refused = send(route, 128, hot).ack;
    assert.equal(refused.result, 'FAILED');
    assert.match(refused.error, /kernel thermal control retained/);
    assert.equal(hot.writes.length, 0);
    const legacy = makeSysfs(pi5Files());
    assert.match(send(route, 128, legacy).ack.error, /user_space thermal governor/);
    assert.equal(legacy.writes.length, 0);
    const pi4 = makeSysfs(pi4Files());
    assert.equal(send(route, 128, pi4).ack.error, 'fan hardware not found');
    assert.equal(pi4.writes.length, 0);
  });
}

test('both profiles ship byte-identical fan code and the same function-node sources', () => {
  for (const rel of ['node-red/osi-health-helper/index.js', 'node-red/osi-command-ingress/command-routing.js', 'node-red/osi-command-ingress/command-ingress.js', 'node-red/osi-lib/index.js', 'flows.json']) {
    assert.deepEqual(fs.readFileSync(path.join(shareDir('bcm2712'), rel)), fs.readFileSync(path.join(shareDir('bcm2709'), rel)), rel);
  }
});

test('the five former fan sites carry no inline sysfs fan code any more, and nothing writes mode=disabled', () => {
  const flows = flowsFor('bcm2712');
  for (const id of ['sys-fan-fn', 'sys-stats-fn', '062a0f9bf66d9789', 'gateway-health-persist-fn']) {
    const func = flows.find((n) => n.id === id).func;
    for (const banned of ['pwm1_enable', "'pwmfan'", 'pwmchip2', 'findFanControl']) {
      assert.ok(!func.includes(banned), `${id} still carries ${banned}`);
    }
  }
  const routing = fs.readFileSync(path.join(shareDir('bcm2712'), 'node-red/osi-command-ingress/command-routing.js'), 'utf8');
  for (const banned of ['pwm1_enable', "'pwmfan'", 'pwmchip2', 'findFanCtrl']) assert.ok(!routing.includes(banned), `command-routing still carries ${banned}`);
  const source = fs.readFileSync(path.join(shareDir('bcm2712'), 'node-red/osi-health-helper/index.js'), 'utf8');
  assert.ok(!/'\/mode',\s*'disabled'/.test(source), 'the helper never writes mode=disabled');
  assert.ok(!source.includes('FAN_ENGAGE_MAX_C'), 'the 70 C engagement limit is gone');
});

test('manual takeover refuses a pre-existing disabled zone after restoring kernel control', () => {
  const sys = makeSysfs(manualKernel({ [TZ + '/mode']: 'disabled', [TZ + '/policy']: 'step_wise', [TZ + '/temp']: '40000' }));
  assert.throws(() => helper.applyFanSpeed(sys, 75), (e) => e.fanCode === 'manual_unsupported');
  assert.equal(sys.get(TZ + '/mode'), 'enabled');
  assert.equal(sys.get(TZ + '/policy'), 'step_wise');
  assert.ok(!sys.writes.some(([file, value]) => file.endsWith('/policy') && value === 'user_space'));
});

test('native fan comparison excludes only expected fan warning diagnostics', () => {
  const { comparable } = require('./lib/valve-ingress-x2-adapters');
  const result = { effects: [], diagnostics: [
    { level: 30, msg: 'X2 fan: pwmchip2 access check failed: fixture IO failure' },
    { level: 30, msg: 'unrelated warning' },
    { level: 20, msg: 'X2 fan: unexpected error' },
  ] };
  assert.deepEqual(comparable(result, 'route/fan-missing').diagnostics, result.diagnostics.slice(1));
  assert.deepEqual(comparable(result, 'route/other').diagnostics, result.diagnostics);
});

for (const profile of PROFILES) test(`${profile}: telemetry warns for failed sysfs reads but stays quiet for absent paths`, async () => {
  const osiDb = { Database: function () { this.run = (sql, params, cb) => cb(null); this.close = (cb) => cb(); } };
  for (const id of ['062a0f9bf66d9789', 'gateway-health-persist-fn']) {
    const failing = makeSysfs(pi4Files(), { readError: (file) => file === TZ + '/temp' || file.endsWith('/get_throttled') });
    const observed = await runNode(profile, id, { fsImpl: failing, libs: { osiDb } });
    assert.ok(observed.warnings.some((message) => /(?:Heartbeat|Gateway health) temp:/.test(message)));
    if (id === 'gateway-health-persist-fn') assert.ok(observed.warnings.some((m) => /Gateway health throttle:/.test(m)));
    const absent = makeSysfs({});
    const quiet = await runNode(profile, id, { fsImpl: absent, libs: { osiDb } });
    assert.ok(!quiet.warnings.some((message) => /(?:Heartbeat|Gateway health) (?:temp|throttle):/.test(message)));
  }
});

test('an incomplete zone scan cannot authorize Auto or manual writes', () => {
  for (const fault of [
    { readdirError: (dir) => dir === '/sys/class/thermal' },
    { readdirError: (dir) => dir === TZ },
    { readError: (file) => file.endsWith('/type') },
  ]) {
    const sys = makeSysfs(userSpaceKernel({ [TZ + '/temp']: '90000' }), fault);
    for (const speed of [0, 75]) assert.throws(() => helper.applyFanSpeed(sys, speed), (e) => e.statusCode === 503);
    assert.equal(helper.readFanState(sys).control, null);
    const warnings = [];
    assert.equal(helper.enforceThermalSafety(sys, (m) => warnings.push(m)).action, 'restore_failed');
    assert.match(warnings[0], /lookup failed/);
    assert.equal(sys.writes.length, 0);
  }
  const free = makeSysfs(pi5Files({ [TZ + '/cdev0/type']: 'other', [TZ + '/cdev1/type']: 'other' }));
  assert.equal(helper.applyFanSpeed(free, 75).applied_pwm, 75);
  assert.equal(helper.applyFanSpeed(free, 0).applied_pwm, 0);
});

test('unreadable mode with user_space is unknown even when cool', () => {
  armed(helper);
  const sys = makeSysfs(manualKernel(), { readError: (file) => file === TZ + '/mode' });
  assert.equal(helper.readFanState(sys).control, null);
  assert.equal(helper.enforceThermalSafety(sys, () => {}).action, 'restore_failed');
  assert.equal(sys.get(TZ + '/policy'), 'step_wise');
});

test('an ignored safety boost is reported while the kernel still gets control', () => {
  const sys = makeSysfs(manualKernel({ [TZ + '/temp']: '90000' }), { ignoreWrite: (file) => file === HW + '/pwm1' });
  const warnings = [];
  const result = helper.enforceThermalSafety(sys, (m) => warnings.push(m));
  assert.equal(result.pwmFailed, true);
  assert.ok(warnings.some((m) => m.includes('PWM hand-back failed')));
  assert.equal(sys.get(TZ + '/policy'), 'step_wise');
});
