#!/usr/bin/env node
// Fan and thermal control (0.9 fan fix): osi-health-helper findFanControl,
// readFanState, applyFanSpeed and enforceThermalSafety, and every path that
// reaches them (Fan Control, System Stats, Build Heartbeat, Persist Gateway
// Health, the SET_FAN command), on both maintained profiles.
//
// Hermetic: the helper takes the fs module as an argument and every node runs
// against an in-memory sysfs. Nothing here reads or writes the real host, and
// this suite proves nothing about real hardware: the "kernel" below is a model
// of the step_wise governor (pwm1 follows the CPU temperature while the zone is
// enabled and not user_space), written from the Pi 5 evidence in the 0.9 polish
// plan. Real-fan behaviour is a separate, gated hardware step.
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

// In-memory sysfs. files: path -> string. dirs derive from the file keys.
// failWrite(path, value) -> true throws EIO. writes records every write attempt.
function makeSysfs(files, options = {}) {
  const store = new Map(Object.entries(files));
  const writes = [];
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
    readdirSync(dir) {
      if (!isDir(dir)) throw enoent(dir);
      return children(dir);
    },
    readFileSync(file) {
      if (options.readError && options.readError(file)) throw Object.assign(new Error('EIO read ' + file), { code: 'EIO' });
      if (!store.has(file)) throw enoent(file);
      return store.get(file) + '\n';
    },
    accessSync(file) {
      if (!store.has(file) && !isDir(file)) throw enoent(file);
    },
    writeFileSync(file, value) {
      writes.push([file, String(value)]);
      if (options.failWrite && options.failWrite(file, String(value))) {
        throw Object.assign(new Error('EIO write ' + file), { code: 'EIO' });
      }
      store.set(file, String(value));
    },
    get(file) { return store.get(file); },
    // A model of the kernel's thermal tick: while the zone is enabled and not
    // user_space, step_wise sets the fan level from the temperature.
    kernelTick() {
      if (store.get(TZ + '/mode') !== 'enabled' || store.get(TZ + '/policy') !== 'step_wise') return;
      const milli = Number(store.get(TZ + '/temp'));
      const level = milli >= 75000 ? 250 : milli >= 67500 ? 175 : milli >= 60000 ? 125 : milli >= 50000 ? 75 : 0;
      store.set(HW + '/pwm1', String(level));
    },
  };
  return api;
}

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
const userSpaceKernel = (overrides = {}) => pi5Files({ [TZ + '/available_policies']: 'step_wise user_space ', ...overrides });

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

test('resolveThermalZone: binds by the pwm-fan cooling device, null otherwise', () => {
  const zone = helper.resolveThermalZone(makeSysfs(pi5Files()));
  assert.deepEqual({ path: zone.path, mode: zone.mode, policy: zone.policy, manual: zone.manual, user: zone.availablePolicies },
    { path: TZ, mode: 'enabled', policy: 'step_wise', manual: false, user: ['step_wise'] });
  assert.equal(helper.resolveThermalZone(makeSysfs(pi4Files())), null);
  assert.equal(helper.resolveThermalZone(makeSysfs({})), null);
  assert.equal(helper.resolveThermalZone(makeSysfs(pi5Files({ [TZ + '/mode']: 'disabled' }))).manual, true);
  assert.equal(helper.resolveThermalZone(makeSysfs(userSpaceKernel({ [TZ + '/policy']: 'user_space' }))).manual, true);
});

// ---------------------------------------------------------------- readFanState
test('readFanState: value, auto/manual control, unreadable value, unobservable control', () => {
  const sys = makeSysfs(pi5Files({ [HW + '/pwm1']: '75' }));
  assert.deepEqual(helper.readFanState(sys), { available: true, type: 'hwmon', value: 75, control: 'auto' });
  sys.store.set(TZ + '/mode', 'disabled');
  assert.equal(helper.readFanState(sys).control, 'manual');
  const unreadable = makeSysfs(pi5Files(), { readError: (f) => f === HW + '/pwm1' });
  assert.deepEqual(helper.readFanState(unreadable), { available: true, type: 'hwmon', value: null, control: 'auto' });
  const unbound = makeSysfs({ '/sys/class/hwmon/hwmon2/name': 'pwmfan', [HW + '/pwm1']: '9' });
  assert.deepEqual(helper.readFanState(unbound), { available: true, type: 'hwmon', value: 9, control: null });
  assert.deepEqual(helper.readFanState(makeSysfs(pi4Files())), { available: false, type: null, value: null, control: null });
});

// ---------------------------------------------------------------- manual speed
test('manual speed on the shipped kernel: thermal_zone0 mode disabled first, then pwm1_enable and pwm1; kernel cannot overwrite it', () => {
  const sys = makeSysfs(pi5Files());
  const out = helper.applyFanSpeed(sys, 128);
  assert.deepEqual(writeLog(sys), ['thermal/thermal_zone0/mode=disabled', 'hwmon/hwmon2/pwm1_enable=1', 'hwmon/hwmon2/pwm1=128']);
  assert.deepEqual(out, { speed: 128, applied_pwm: 128, fan_control_mode: 'manual' });
  sys.kernelTick();
  assert.equal(sys.get(HW + '/pwm1'), '128', 'a disabled zone leaves the manual speed alone');
});

test('control experiment: without taking the zone out of the loop the modelled kernel resets pwm1 (the live Pi 5 defect)', () => {
  const sys = makeSysfs(pi5Files());
  sys.writeFileSync(HW + '/pwm1_enable', '1');
  sys.writeFileSync(HW + '/pwm1', '128');
  sys.kernelTick();
  assert.equal(sys.get(HW + '/pwm1'), '0');
});

test('manual speed on a kernel with user_space: policy user_space, zone stays enabled', () => {
  const sys = makeSysfs(userSpaceKernel());
  const out = helper.applyFanSpeed(sys, 75);
  assert.deepEqual(writeLog(sys), ['thermal/thermal_zone0/policy=user_space', 'hwmon/hwmon2/pwm1_enable=1', 'hwmon/hwmon2/pwm1=75']);
  assert.equal(sys.get(TZ + '/mode'), 'enabled', 'the critical trip stays armed');
  assert.equal(out.fan_control_mode, 'manual');
  sys.kernelTick();
  assert.equal(sys.get(HW + '/pwm1'), '75');
});

test('speed 0: pwm1 cleared first, then step_wise / enabled restored; pwm1_enable is left alone', () => {
  const stock = makeSysfs(pi5Files({ [TZ + '/mode']: 'disabled', [HW + '/pwm1']: '128' }));
  const out = helper.applyFanSpeed(stock, 0);
  assert.deepEqual(writeLog(stock), ['hwmon/hwmon2/pwm1=0', 'thermal/thermal_zone0/mode=enabled']);
  assert.deepEqual(out, { speed: 0, applied_pwm: 0, fan_control_mode: 'auto' });

  const userSpace = makeSysfs(userSpaceKernel({ [TZ + '/policy']: 'user_space', [HW + '/pwm1']: '75' }));
  helper.applyFanSpeed(userSpace, 0);
  assert.deepEqual(writeLog(userSpace), ['hwmon/hwmon2/pwm1=0', 'thermal/thermal_zone0/policy=step_wise']);

  const already = makeSysfs(pi5Files());
  helper.applyFanSpeed(already, 0);
  assert.deepEqual(writeLog(already), ['hwmon/hwmon2/pwm1=0'], 'nothing to restore when the kernel already controls the fan');
});

test('speed 0 above the restore temperature: kernel resumes and ramps the fan', () => {
  const sys = makeSysfs(pi5Files({ [TZ + '/mode']: 'disabled', [HW + '/pwm1']: '75', [TZ + '/temp']: '62000' }));
  helper.applyFanSpeed(sys, 0);
  sys.kernelTick();
  assert.equal(sys.get(HW + '/pwm1'), '125');
});

test('speed is clamped to 0-255 and rounded; a non-number is refused before any write', () => {
  const sys = makeSysfs(pi5Files());
  assert.equal(helper.applyFanSpeed(sys, 300.4).speed, 255);
  assert.equal(helper.applyFanSpeed(sys, 0.4).speed, 0);
  assert.equal(helper.applyFanSpeed(sys, -9).speed, 0);
  const none = makeSysfs(pi5Files());
  assert.throws(() => helper.applyFanSpeed(none, NaN), /speed must be a number/);
  assert.equal(none.writes.length, 0);
});

// ---------------------------------------------------------------- failures
test('a failed pwm1 write after taking manual control hands the zone back (never leaves the kernel off)', () => {
  for (const failing of ['pwm1', 'pwm1_enable']) {
    const sys = makeSysfs(pi5Files(), { failWrite: (f) => f.endsWith('/' + failing) });
    assert.throws(() => helper.applyFanSpeed(sys, 128), (e) => e.fanCode === 'write_failed' && e.statusCode === 503);
    assert.equal(sys.get(TZ + '/mode'), 'enabled', failing + ': zone restored');
    assert.equal(helper.readFanState(sys).control, 'auto');
  }
  const userSpace = makeSysfs(userSpaceKernel(), { failWrite: (f) => f.endsWith('/pwm1') });
  assert.throws(() => helper.applyFanSpeed(userSpace, 128), (e) => e.fanCode === 'write_failed');
  assert.equal(userSpace.get(TZ + '/policy'), 'step_wise', 'user_space policy restored');
});

test('a failed zone write leaves nothing switched and writes no pwm', () => {
  const sys = makeSysfs(pi5Files(), { failWrite: (f) => f === TZ + '/mode' });
  assert.throws(() => helper.applyFanSpeed(sys, 128), (e) => e.fanCode === 'write_failed');
  assert.equal(sys.get(TZ + '/mode'), 'enabled');
  assert.deepEqual(writeLog(sys), ['thermal/thermal_zone0/mode=disabled'], 'no pwm1_enable / pwm1 after a failed takeover');
});

test('a failed rollback is reported as restore_failed, and the health tick finishes the restore later', () => {
  let rollbackBroken = true;
  const sys = makeSysfs(pi5Files(), { failWrite: (f, v) => f.endsWith('/pwm1') || (rollbackBroken && f === TZ + '/mode' && v === 'enabled') });
  assert.throws(() => helper.applyFanSpeed(sys, 128), (e) => e.fanCode === 'restore_failed' && e.statusCode === 500);
  assert.equal(sys.get(TZ + '/mode'), 'disabled', 'the zone really is still off');
  const said = [];
  assert.equal(helper.enforceThermalSafety(sys, (m) => said.push(m)).action, 'none', 'cool: the tick leaves a manual fan alone');
  rollbackBroken = false;
  sys.store.set(TZ + '/temp', '80000');
  assert.equal(helper.enforceThermalSafety(sys, (m) => said.push(m)).action, 'restored');
  assert.equal(sys.get(TZ + '/mode'), 'enabled');
});

test('speed 0 with a failing pwm1 write still restores the zone, then reports the failure', () => {
  const sys = makeSysfs(pi5Files({ [TZ + '/mode']: 'disabled' }), { failWrite: (f) => f.endsWith('/pwm1') });
  assert.throws(() => helper.applyFanSpeed(sys, 0), (e) => e.fanCode === 'write_failed');
  assert.equal(sys.get(TZ + '/mode'), 'enabled');
});

test('speed 0 with the restore failing is restore_failed, not a quiet success', () => {
  const sys = makeSysfs(pi5Files({ [TZ + '/mode']: 'disabled' }), { failWrite: (f) => f === TZ + '/mode' });
  assert.throws(() => helper.applyFanSpeed(sys, 0), (e) => e.fanCode === 'restore_failed');
});

// ---------------------------------------------------------------- engage limit
test('a manual speed is refused at 70 C and above, or when the temperature cannot be read', () => {
  for (const temp of ['70000', '74000', '90000']) {
    const sys = makeSysfs(pi5Files({ [TZ + '/temp']: temp }));
    assert.throws(() => helper.applyFanSpeed(sys, 75), (e) => e.fanCode === 'thermal_limit' && e.statusCode === 409, temp);
    assert.equal(sys.writes.length, 0, temp + ': kernel control untouched');
  }
  const justBelow = makeSysfs(pi5Files({ [TZ + '/temp']: '69900' }));
  assert.equal(helper.applyFanSpeed(justBelow, 75).fan_control_mode, 'manual');
  const unreadable = makeSysfs(pi5Files(), { readError: (f) => f === TZ + '/temp' });
  assert.throws(() => helper.applyFanSpeed(unreadable, 75), (e) => e.fanCode === 'thermal_limit');
  assert.equal(unreadable.writes.length, 0);
  const hotWhileManual = makeSysfs(pi5Files({ [TZ + '/mode']: 'disabled', [TZ + '/temp']: '72000' }));
  assert.throws(() => helper.applyFanSpeed(hotWhileManual, 128), (e) => e.fanCode === 'thermal_limit');
  assert.equal(hotWhileManual.get(TZ + '/mode'), 'enabled', 'a refusal while manual also hands the zone back');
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

// ---------------------------------------------------------------- 75 C safety
test('enforceThermalSafety: restores at 75.0 C and above, not at 74.9 C', () => {
  assert.equal(helper.FAN_RESTORE_C, 75);
  const below = makeSysfs(pi5Files({ [TZ + '/mode']: 'disabled', [TZ + '/temp']: '74900' }));
  assert.deepEqual(helper.enforceThermalSafety(below, () => assert.fail('no warning below the threshold')), { action: 'none', tempC: 74.9 });
  assert.equal(below.writes.length, 0);
  for (const temp of ['75000', '75100', '101000']) {
    const sys = makeSysfs(pi5Files({ [TZ + '/mode']: 'disabled', [HW + '/pwm1']: '75', [TZ + '/temp']: temp }));
    const said = [];
    const out = helper.enforceThermalSafety(sys, (m) => said.push(m));
    assert.equal(out.action, 'restored', temp);
    assert.equal(sys.get(TZ + '/mode'), 'enabled');
    assert.equal(said.length, 1);
    assert.match(said[0], /^Thermal safety override: CPU at \d+\.\d C \(>= 75 C\); kernel thermal control restored/);
    sys.kernelTick();
    assert.equal(sys.get(HW + '/pwm1'), '250', 'the modelled kernel takes the fan to its top level after the restore');
  }
});

test('enforceThermalSafety: user_space policy is restored to step_wise; an unreadable temperature restores too', () => {
  const sys = makeSysfs(userSpaceKernel({ [TZ + '/policy']: 'user_space', [TZ + '/temp']: '80000' }));
  assert.equal(helper.enforceThermalSafety(sys, () => {}).action, 'restored');
  assert.equal(sys.get(TZ + '/policy'), 'step_wise');
  const blind = makeSysfs(pi5Files({ [TZ + '/mode']: 'disabled' }), { readError: (f) => f === TZ + '/temp' });
  const said = [];
  assert.equal(helper.enforceThermalSafety(blind, (m) => said.push(m)).action, 'restored');
  assert.match(said[0], /CPU temperature unreadable/);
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
  let broken = true;
  const sys = makeSysfs(pi5Files({ [TZ + '/mode']: 'disabled', [TZ + '/temp']: '90000' }), { failWrite: () => broken });
  const said = [];
  const out = helper.enforceThermalSafety(sys, (m) => said.push(m));
  assert.equal(out.action, 'restore_failed');
  assert.match(said[0], /^Thermal safety override FAILED: CPU at 90\.0 C/);
  assert.equal(sys.get(TZ + '/mode'), 'disabled');
  broken = false;
  assert.equal(helper.enforceThermalSafety(sys, () => {}).action, 'restored');
  const hostile = { readdirSync() { throw new Error('boom'); } };
  assert.deepEqual(helper.enforceThermalSafety(hostile, () => {}), { action: 'none' });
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

    const manual = makeSysfs(pi5Files());
    const set = await request({ speed: 128 }, manual);
    assert.equal(set.value.statusCode, 200);
    assert.deepEqual(set.value.payload, { speed: 128, success: true, fan_value: 128, fan_control_mode: 'manual', requested_by: 'grower' });
    assert.equal(manual.get(TZ + '/mode'), 'disabled');

    const auto = await request({ speed: 0 }, manual);
    assert.equal(auto.value.statusCode, 200);
    assert.equal(auto.value.payload.fan_control_mode, 'auto');
    assert.equal(manual.get(TZ + '/mode'), 'enabled');

    const hot = makeSysfs(pi5Files({ [TZ + '/temp']: '71000' }));
    const refused = await request({ speed: 128 }, hot);
    assert.equal(refused.value.statusCode, 409);
    assert.match(refused.value.payload.error, /kernel thermal control retained/);
    assert.equal(hot.writes.length, 0);

    const broken = makeSysfs(pi5Files(), { failWrite: (f, v) => f.endsWith('/pwm1') || (f === TZ + '/mode' && v === 'enabled') });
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
    const pi5 = makeSysfs(pi5Files({ [HW + '/pwm1']: '75', [TZ + '/mode']: 'disabled' }), {});
    pi5.store.set('/sys/class/thermal/thermal_zone0/temp', '42500');
    const stats = await runNode(profile, 'sys-stats-fn', { fsImpl: pi5 });
    assert.equal(stats.msg.statusCode, 200);
    assert.deepEqual(
      [stats.msg.payload.fan_available, stats.msg.payload.fan_mode, stats.msg.payload.fan_value, stats.msg.payload.fan_max, stats.msg.payload.fan_control_mode],
      [true, 'pwm', 75, 255, 'manual']);
    assert.equal(pi5.writes.length, 0, 'reading stats never writes');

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

    const hot = makeSysfs(pi5Files({ [TZ + '/mode']: 'disabled', [HW + '/pwm1']: '128', [TZ + '/temp']: '76000' }));
    const hotOut = await tick(hot);
    assert.equal(hot.get(TZ + '/mode'), 'enabled');
    assert.ok(hotOut.warnings.some((m) => /^Thermal safety override: CPU at 76\.0 C/.test(m)));
    assert.equal(rows.at(-1)[7], 128, 'the sample still records the fan value');

    const cool = makeSysfs(pi5Files({ [TZ + '/mode']: 'disabled', [HW + '/pwm1']: '128', [TZ + '/temp']: '60000' }));
    await tick(cool);
    assert.equal(cool.get(TZ + '/mode'), 'disabled', 'a cool manual fan is left alone');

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

  test(`${profile}: SET_FAN command: manual, auto, thermal refusal and Pi 4 failure all reach the cloud acknowledgement`, () => {
    const { routeNonValveCommand } = require(path.join(shareDir(profile), 'node-red/osi-command-ingress/command-routing.js'));
    const send = (speed, sys) => {
      const warnings = [];
      const msg = { _msgid: 'm1' };
      const out = routeNonValveCommand(msg, {
        cmd: { commandId: 'c1', eventUuid: 'e1', aggregateType: 'device', aggregateKey: 'k', speed },
        commandType: 'SET_FAN',
        piEui: '0016C001F1000001',
        env: { get: () => undefined },
        global: { get: (k) => (k === 'fs' ? sys : undefined) },
        node: { warn: (m) => warnings.push(m) },
        setTimeout,
        osiLib: { require: (name) => (name === 'health-helper' ? { ok: true, value: helperFor(profile) } : { ok: false, error: 'x' }) },
      });
      const ack = JSON.parse(out[2].payload);
      return { ack, warnings };
    };
    const sys = makeSysfs(pi5Files());
    assert.equal(send(128, sys).ack.result, 'SUCCESS');
    assert.deepEqual(writeLog(sys), ['thermal/thermal_zone0/mode=disabled', 'hwmon/hwmon2/pwm1_enable=1', 'hwmon/hwmon2/pwm1=128']);
    assert.equal(send(0, sys).ack.result, 'SUCCESS');
    assert.equal(sys.get(TZ + '/mode'), 'enabled');

    const hot = makeSysfs(pi5Files({ [TZ + '/temp']: '73000' }));
    const refused = send(200, hot).ack;
    assert.equal(refused.result, 'FAILED');
    assert.match(refused.error, /kernel thermal control retained/);
    assert.equal(hot.writes.length, 0);

    const pi4 = makeSysfs(pi4Files());
    const none = send(128, pi4).ack;
    assert.deepEqual([none.result, none.error], ['FAILED', 'fan hardware not found']);
    assert.equal(pi4.writes.length, 0);

    const noHelper = routeNonValveCommand({ _msgid: 'm2' }, {
      cmd: { commandId: 'c2', speed: 10 }, commandType: 'SET_FAN', piEui: 'E', env: { get: () => undefined },
      global: { get: () => makeSysfs(pi5Files()) }, node: { warn() {} }, setTimeout,
      osiLib: { require: () => ({ ok: false, error: 'quarantined' }) },
    });
    assert.match(JSON.parse(noHelper[2].payload).error, /fan helper unavailable: quarantined/);
  });
}

test('both profiles ship byte-identical fan code and the same function-node sources', () => {
  for (const rel of ['node-red/osi-health-helper/index.js', 'node-red/osi-command-ingress/command-routing.js', 'node-red/osi-command-ingress/command-ingress.js', 'node-red/osi-lib/index.js', 'flows.json']) {
    assert.deepEqual(fs.readFileSync(path.join(shareDir('bcm2712'), rel)), fs.readFileSync(path.join(shareDir('bcm2709'), rel)), rel);
  }
});

test('the five former fan sites carry no inline sysfs fan code any more', () => {
  const flows = flowsFor('bcm2712');
  for (const id of ['sys-fan-fn', 'sys-stats-fn', '062a0f9bf66d9789', 'gateway-health-persist-fn']) {
    const func = flows.find((n) => n.id === id).func;
    for (const banned of ['pwm1_enable', "'pwmfan'", 'pwmchip2', 'findFanControl']) {
      assert.ok(!func.includes(banned), `${id} still carries ${banned}`);
    }
  }
  const routing = fs.readFileSync(path.join(shareDir('bcm2712'), 'node-red/osi-command-ingress/command-routing.js'), 'utf8');
  for (const banned of ['pwm1_enable', "'pwmfan'", 'pwmchip2', 'findFanCtrl']) assert.ok(!routing.includes(banned), `command-routing still carries ${banned}`);
});
