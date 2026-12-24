'use strict';
// lib/host-fs.js. isolate() replaces functions of node:fs and node:os for the
// whole process, so every isolated check runs in a child process.
const test = require('node:test');
const assert = require('node:assert');
const fs = require('node:fs'), os = require('node:os'), path = require('node:path');
const { execFileSync, spawnSync } = require('node:child_process');
const { compare } = require('../lib/compare');
const { DEFAULT_HOST, checkScenario, seedHost, writeHost, readHost, confine } = require('../lib/host-fs');

const HOST_FS = path.join(__dirname, '../lib/host-fs.js');
const HELPER = path.join(__dirname, '../../../conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-health-helper');
const TEMP = '/sys/class/thermal/thermal_zone0/temp';
const POLICY = '/sys/class/thermal/thermal_zone0/policy';
const HARNESS = path.join(__dirname, '..');
const file = (utf8) => ({ type: 'file', utf8 });

function tmpRun(t, host = {}) {
  const run = fs.realpathSync(fs.mkdtempSync(path.join(os.tmpdir(), 'host-fs-')));
  t.after(() => fs.rmSync(run, { recursive: true, force: true }));
  seedHost(run, host);
  return run;
}

// Runs body in an isolated child and returns the value it resolves to.
function isolated(run, body, setup = 'isolate(RUN)') {
  const program = `(async () => {
    const RUN = ${JSON.stringify(run)};
    require(${JSON.stringify(HOST_FS)}).${setup};
    const fs = require('node:fs'), os = require('node:os'), assert = require('node:assert');
    const value = await (async () => { ${body} })();
    process.stdout.write(JSON.stringify(value ?? null));
  })().catch((error) => { console.error(error); process.exit(1); });`;
  return JSON.parse(execFileSync(process.execPath, ['-e', program], { encoding: 'utf8', cwd: run }));
}

test('every way of reading a synthetic file returns the run\'s content', (t) => {
  const run = tmpRun(t, { '/proc/version': 'synthetic\n' });
  const got = isolated(run, `
    const { promisify } = require('node:util'), text = async (stream) => { let s = ''; for await (const c of stream) s += c; return s; };
    const p = '/proc/version', viaFd = (fd) => { try { return fs.readFileSync(fd, 'utf8'); } finally { fs.closeSync(fd); } };
    const handle = await fs.promises.open(p), viaHandle = await handle.readFile('utf8'); await handle.close();
    const esm = await import('node:fs');
    return {
      readFileSync: fs.readFileSync(p, 'utf8'), readFile: await promisify(fs.readFile)(p, 'utf8'),
      promises: await fs.promises.readFile(p, 'utf8'), promisesModule: await require('node:fs/promises').readFile(p, 'utf8'),
      open: viaFd(await promisify(fs.open)(p, 'r')), openSync: viaFd(fs.openSync(p)), viaHandle,
      createReadStream: await text(fs.createReadStream(p)), ReadStream: await text(new fs.ReadStream(p)),
      esm: esm.readFileSync(p, 'utf8'), esmDefault: esm.default.readFileSync(p, 'utf8'),
      buffer: fs.readFileSync(Buffer.from(p), 'utf8'), url: fs.readFileSync(new URL('file://' + p), 'utf8'),
      dotdot: fs.readFileSync('/sys/../proc/./version', 'utf8'), slashes: fs.readFileSync('//proc//version', 'utf8'),
      relative: fs.readFileSync(require('node:path').relative(process.cwd(), p), 'utf8'),
    };`);
  assert.strictEqual(Object.keys(got).length, 16);
  for (const [how, text] of Object.entries(got)) assert.strictEqual(text, 'synthetic\n', how);
});

test('statfs of /data answers for the run directory, not for the machine', (t) => {
  const run = tmpRun(t);
  const got = isolated(run, `
    const { promisify } = require('node:util'), codes = [];
    const all = [async () => fs.statfsSync('/data'), () => promisify(fs.statfs)('/data'), () => fs.promises.statfs('/data')];
    for (const call of all) codes.push(await call().then(() => 'ok', (e) => e.code));
    fs.mkdirSync(RUN + '/data');
    for (const call of all) codes.push((await call()).type === fs.statfsSync(RUN).type);
    return codes;`);
  assert.deepStrictEqual(got, ['ENOENT', 'ENOENT', 'ENOENT', true, true, true]);
});

test('what the run does not hold is ENOENT, although this machine has it', (t) => {
  const real = ['/proc/version', '/proc/self/status', '/proc/self/maps', '/proc/cpuinfo', '/sys/kernel', '/sys/devices/system'];
  assert.ok(real.filter((p) => fs.existsSync(p)).length >= 4, 'the machine must hold files the run does not');
  const run = tmpRun(t);
  isolated(run, `
    const { promisify } = require('node:util');
    const missing = { code: 'ENOENT' };
    for (const p of ${JSON.stringify(real)}) {
      for (const name of ['readFileSync', 'openSync', 'readdirSync', 'opendirSync', 'statSync', 'lstatSync', 'accessSync', 'realpathSync', 'readlinkSync', 'statfsSync', 'unlinkSync']) {
        assert.throws(() => fs[name](p), missing, name + ' ' + p);
      }
      assert.throws(() => fs.realpathSync.native(p), missing, p);
      assert.throws(() => fs.copyFileSync(p, RUN + '/copy'), missing, p);
      assert.strictEqual(fs.existsSync(p), false, p);
      assert.strictEqual(await promisify(fs.exists)(p), false, p);
      for (const name of ['readFile', 'open', 'readdir', 'opendir', 'stat', 'lstat', 'access', 'realpath', 'readlink', 'statfs']) {
        await assert.rejects(promisify(fs[name])(p), missing, name + ' ' + p);
        await assert.rejects(fs.promises[name](p), missing, 'promises.' + name + ' ' + p);
      }
      await assert.rejects(promisify(fs.realpath.native)(p), missing, p);
      await assert.rejects(require('node:events').once(fs.createReadStream(p), 'open'), missing, p);
    }`);
});

test('every fs function that is not a class is replaced', (t) => {
  const run = tmpRun(t);
  const kept = isolated(run, `
    const own = [fs, fs.promises].flatMap((api) => Object.keys(api).filter((name) => typeof api[name] === 'function' && !/linkText\\(args\\[0\\]\\) : map\\(args\\[0\\], /.test(Function.prototype.toString.call(api[name]))));
    return own;`);
  assert.deepStrictEqual(kept.filter((name) => !/^[A-Z_]/.test(name)), []);
});

test('writes, renames and links stay below the run', (t) => {
  const run = tmpRun(t);
  isolated(run, `
    fs.writeFileSync('${POLICY}', 'user_space');
    fs.appendFileSync('/proc/loadavg', 'more');
    fs.writeFileSync('/sys/from', 'moved'); fs.renameSync('/sys/from', '/sys/to');
    fs.linkSync('/sys/to', '/proc/hard'); fs.symlinkSync('/sys/to', '/proc/soft');
    await new Promise((done) => fs.createWriteStream('/sys/stream').end('streamed', done));
    assert.throws(() => fs.writeFileSync('/proc/none/x', 'x'), { code: 'ENOENT' });`);
  assert.deepStrictEqual(readHost(run)[POLICY], file('user_space'));
  assert.deepStrictEqual(readHost(run)['/proc/loadavg'], file(DEFAULT_HOST['/proc/loadavg'] + 'more'));
  for (const [name, text] of [['sys/to', 'moved'], ['proc/hard', 'moved'], ['proc/soft', 'moved'], ['sys/stream', 'streamed']]) {
    assert.strictEqual(fs.readFileSync(path.join(run, name), 'utf8'), text);
  }
  assert.strictEqual(fs.readlinkSync(path.join(run, 'proc/soft')), path.join(run, 'sys/to'));
});

test('paths outside /sys and /proc are left alone', (t) => {
  const run = tmpRun(t);
  fs.mkdirSync(path.join(run, 'system')); fs.writeFileSync(path.join(run, 'system/proc'), 'plain');
  isolated(run, "fs.cpSync(RUN + '/system', RUN + '/copied', { recursive: true });"); // as the release-smoke runtime does
  assert.strictEqual(fs.readFileSync(path.join(run, 'copied/proc'), 'utf8'), 'plain');
  assert.strictEqual(isolated(run, `return fs.readFileSync(RUN + '/system/proc', 'utf8') + fs.existsSync('/system') + fs.existsSync('/usr');`), 'plainfalsetrue');
});

test('os memory, load, uptime and CPUs come from the run\'s procfs', (t) => {
  const run = tmpRun(t);
  const read = 'return [os.totalmem(), os.freemem(), os.loadavg(), os.uptime(), os.cpus().length];';
  assert.deepStrictEqual(isolated(run, read), [8000000 * 1024, 6000000 * 1024, [0.25, 0.5, 0.75], 86400, 4]);
  writeHost(run, { '/proc/meminfo': 'MemTotal: 1000 kB\nMemFree: 300 kB\nMemAvailable: 0 kB\n', '/proc/loadavg': '4.00 3.00 2.00 1/1 1\n' });
  assert.deepStrictEqual(isolated(run, read).slice(0, 3), [1000 * 1024, 300 * 1024, [4, 3, 2]]);
  writeHost(run, { '/proc/meminfo': null, '/proc/loadavg': null, '/proc/uptime': null, '/proc/stat': null });
  isolated(run, "for (const name of ['totalmem', 'freemem', 'loadavg', 'uptime', 'cpus']) assert.throws(() => os[name](), { code: 'ENOENT' }, name);");
});

test('the shipped health helper reads and writes only the synthetic fan', (t) => {
  const run = tmpRun(t, { [POLICY]: 'user_space\n', '/sys/class/hwmon/hwmon1/pwm1': '128\n' });
  const got = isolated(run, `
    const helper = require(${JSON.stringify(HELPER)}), warnings = [];
    const before = helper.readFanState(fs), action = helper.enforceThermalSafety(fs, (m) => warnings.push(m)).action;
    return { before, action, after: helper.readFanState(fs), warnings: warnings.length };`);
  assert.deepStrictEqual(got, { before: { available: true, type: 'hwmon', value: 128, control: 'manual' }, action: 'restored',
    after: { available: true, type: 'hwmon', value: 255, control: 'auto' }, warnings: 1 });
});

// An outside directory with a sentinel, and links to it from both trees.
function escapes(t) {
  const run = tmpRun(t), outside = fs.realpathSync(fs.mkdtempSync(path.join(os.tmpdir(), 'host-fs-outside-')));
  t.after(() => fs.rmSync(outside, { recursive: true, force: true }));
  fs.writeFileSync(path.join(outside, 'sentinel'), 'outside\n');
  const link = (target, at) => fs.symlinkSync(target, path.join(run, at));
  link('/', 'sys/machine'); link(outside, 'sys/abs'); link(path.relative(path.join(run, 'proc'), outside), 'proc/rel');
  link(path.join(outside, 'sentinel'), 'sys/direct'); link('/sys/abs', 'proc/native'); link('abs', 'sys/chain'); link('loop', 'sys/loop');
  link('/proc', 'alias'); link('/usr', 'usr');
  const untouched = () => assert.deepStrictEqual([fs.readdirSync(outside), fs.readFileSync(path.join(outside, 'sentinel'), 'utf8')], [['sentinel'], 'outside\n']);
  return { run, outside, untouched };
}

test('a link out of the synthetic trees is refused for reads and writes, and the outside is untouched', (t) => {
  const { run, outside, untouched } = escapes(t);
  isolated(run, `
    const { promisify } = require('node:util');
    const refused = { code: 'ENOTDIR' };
    const files = ['/sys/machine${outside}/sentinel', '/sys/abs/sentinel', '/proc/rel/sentinel', '/sys/direct', '/sys/chain/sentinel', RUN + '/sys/abs/sentinel', '/sys/machine/proc/uptime', '/sys/machine/sys/kernel'];
    const reads = ['readFile', 'open', 'stat', 'lstat', 'access', 'realpath', 'readlink', 'readdir', 'opendir', 'statfs'];
    const writes = { writeFile: ['x'], appendFile: ['x'], truncate: [0], chmod: [0o777], utimes: [1, 1], unlink: [], rename: [RUN + '/taken'], mkdir: [{ recursive: true }], rm: [], copyFile: [RUN + '/taken'] };
    for (const p of files) {
      for (const [name, rest] of [...reads.map((name) => [name, []]), ...Object.entries(writes)]) {
        assert.throws(() => fs[name + 'Sync'](p, ...rest), refused, name + 'Sync ' + p);
        await assert.rejects(promisify(fs[name])(p, ...rest), refused, name + ' ' + p);
        await assert.rejects(fs.promises[name](p, ...rest), refused, 'promises.' + name + ' ' + p);
      }
      assert.strictEqual(fs.existsSync(p), false, p);
      await assert.rejects(require('node:events').once(fs.createReadStream(p), 'open'), refused, p);
      await assert.rejects(require('node:events').once(fs.createWriteStream(p), 'open'), refused, p);
      fs.writeFileSync(RUN + '/mine', 'x');
      for (const name of ['copyFileSync', 'renameSync', 'linkSync', 'cpSync']) assert.throws(() => fs[name](RUN + '/mine', p), refused, name + ' to ' + p);
    }
    for (const p of ['/sys/abs/new', '/proc/rel/new/deep', '/sys/chain/new']) {
      assert.throws(() => fs.writeFileSync(p, 'x'), refused, p);
      assert.throws(() => fs.mkdirSync(p, { recursive: true }), refused, p);
      assert.throws(() => fs.symlinkSync('x', p), refused, p);
    }
    // These follow nested links on their own.
    for (const from of ['/sys', RUN]) {
      for (const dereference of [true, false]) assert.throws(() => fs.cpSync(from, RUN + '/copy', { recursive: true, dereference }), refused);
      assert.throws(() => fs.readdirSync(from, { recursive: true }), refused);
      await assert.rejects(fs.promises.readdir(from, { recursive: true }), refused);
    }
    assert.throws(() => fs.readFileSync('/sys/loop'), refused);`);
  untouched();
});

// The link's bytes name a file; decoded with replacement characters they name
// nothing, so a lossy check would approve what the kernel then follows.
test('a link or path that is not UTF-8 is refused, and what it leads to is untouched', (t) => {
  const { run, outside, untouched } = escapes(t);
  const raw = Buffer.from([0x62, 0xff]), inSys = (name) => Buffer.concat([Buffer.from(run + '/sys/'), name]);
  fs.symlinkSync(outside, inSys(raw)); // <run>/sys/b\xff -> outside
  fs.symlinkSync(raw, path.join(run, 'sys/lossy')); // relative, by bytes
  fs.symlinkSync(inSys(raw), path.join(run, 'proc/lossy'));
  assert.strictEqual(fs.readFileSync(path.join(run, 'sys/lossy/sentinel'), 'utf8'), 'outside\n', 'the kernel follows it');
  isolated(run, `
    const { promisify } = require('node:util');
    const refused = { code: 'ENOTDIR' }, raw = Buffer.from([0x62, 0xff]);
    const paths = ['/sys/lossy/sentinel', '/proc/lossy/sentinel', RUN + '/sys/lossy/sentinel', Buffer.from('/sys/lossy/sentinel'),
      Buffer.concat([Buffer.from('/sys/'), raw, Buffer.from('/sentinel')]), Buffer.concat([Buffer.from(RUN + '/sys/'), raw, Buffer.from('/sentinel')])];
    for (const p of paths) {
      for (const [name, ...rest] of [['readFile'], ['stat'], ['lstat'], ['writeFile', 'x'], ['appendFile', 'x'], ['truncate', 0], ['unlink'], ['rename', RUN + '/taken']]) {
        assert.throws(() => fs[name + 'Sync'](p, ...rest), refused, name + 'Sync ' + p);
        await assert.rejects(promisify(fs[name])(p, ...rest), refused, name + ' ' + p);
        await assert.rejects(fs.promises[name](p, ...rest), refused, 'promises.' + name + ' ' + p);
      }
    }
    for (const p of ['/sys/lossy', '/proc/lossy']) for (const name of ['readdirSync', 'readlinkSync', 'unlinkSync']) assert.throws(() => fs[name](p), refused, name + ' ' + p);`);
  for (const p of ['/sys/lossy/sentinel', '/proc/lossy/new']) {
    for (const value of ['x', null]) assert.throws(() => writeHost(run, { [p]: value }), /a link leaves the synthetic host/, p);
  }
  untouched();
});

test('a link that goes out and comes back in is refused, and the link outside stays', (t) => {
  const run = tmpRun(t), outside = fs.realpathSync(fs.mkdtempSync(path.join(os.tmpdir(), 'host-fs-outside-')));
  t.after(() => fs.rmSync(outside, { recursive: true, force: true }));
  fs.symlinkSync(path.join(run, 'sys/class'), path.join(outside, 'back'));
  fs.symlinkSync(path.join(run, POLICY), path.join(outside, 'policy'));
  fs.symlinkSync(outside, path.join(run, 'sys/out'));
  fs.symlinkSync(path.join(outside, 'policy'), path.join(run, 'sys/leaf'));
  fs.symlinkSync(path.relative(path.join(run, 'proc'), path.join(outside, 'back')), path.join(run, 'proc/back'));
  fs.symlinkSync('../../' + path.basename(run) + '/sys/class', path.join(run, 'sys/round'));
  fs.mkdirSync(path.join(run, 'data')); fs.symlinkSync('../sys/class', path.join(run, 'data/back'));
  fs.symlinkSync('../data/back', path.join(run, 'sys/data'));
  assert.strictEqual(fs.realpathSync(path.join(run, 'sys/out/policy')), path.join(run, POLICY), 'the last stop is inside the run');
  const before = JSON.stringify(readHost(run)), policy = '/thermal/thermal_zone0/policy';
  isolated(run, `
    const { promisify } = require('node:util');
    const refused = { code: 'ENOTDIR' };
    const paths = ['/sys/out/policy', '/sys/out/back${policy}', '/sys/leaf', '/proc/back${policy}', '/sys/round${policy}', '/sys/data${policy}', '/sys/out/back', RUN + '/sys/out/policy'];
    for (const p of paths) {
      for (const [name, ...rest] of [['readFile'], ['stat'], ['lstat'], ['readlink'], ['realpath'], ['writeFile', 'x'], ['unlink'], ['rm', { recursive: true, force: false }], ['rename', RUN + '/taken']]) {
        assert.throws(() => fs[name + 'Sync'](p, ...rest), refused, name + 'Sync ' + p);
        await assert.rejects(promisify(fs[name])(p, ...rest), refused, name + ' ' + p);
        await assert.rejects(fs.promises[name](p, ...rest), refused, 'promises.' + name + ' ' + p);
      }
      assert.throws(() => fs.symlinkSync('x', p), refused, 'symlink at ' + p);
    }`);
  for (const p of ['/sys/out/policy', '/sys/out/back/new', '/proc/back/new', '/sys/round/new', '/sys/data/new']) {
    for (const value of ['x', null]) assert.throws(() => writeHost(run, { [p]: value }), /a link leaves the synthetic host/, p);
  }
  assert.strictEqual(JSON.stringify(readHost(run)), before);
  assert.deepStrictEqual(fs.readdirSync(outside).map((name) => [name, fs.readlinkSync(path.join(outside, name))]),
    [['back', path.join(run, 'sys/class')], ['policy', path.join(run, POLICY)]]);
});

test('the operation gets the resolved path; an entry operation keeps the link it names', (t) => {
  const run = tmpRun(t), link = '/sys/class/thermal/thermal_zone0/cdev0', target = path.join(run, 'sys/class/thermal/cooling_device0');
  fs.symlinkSync(path.join(run, 'sys/class/thermal'), path.join(run, 'proc/abs')); // as symlinkSync writes it for /sys/...
  const got = isolated(run, `
    const failed = (call) => { try { call(); } catch (error) { return error.path; } };
    const lists = [fs.readlinkSync('${link}'), fs.lstatSync('${link}').isSymbolicLink(), fs.statSync('${link}').isDirectory()];
    const paths = [failed(() => fs.readFileSync('${link}/none')), failed(() => fs.unlinkSync('/proc/abs/thermal_zone0/cdev0/none'))];
    fs.renameSync('${link}', '/sys/class/thermal/thermal_zone0/moved'); fs.unlinkSync('/sys/class/thermal/thermal_zone0/moved');
    return { lists, paths, type: fs.readFileSync('/proc/abs/cooling_device0/type', 'utf8') };`);
  assert.deepStrictEqual(got.lists, ['../cooling_device0', true, true]);
  assert.deepStrictEqual(got.paths, [target + '/none', target + '/none']);
  assert.strictEqual(got.type, 'pwm-fan\n');
});

test('the machine\'s /sys and /proc are refused through a link or a working directory elsewhere', (t) => {
  const { run } = escapes(t);
  isolated(run, `
    const refused = { code: 'ENOTDIR' };
    for (const p of [RUN + '/alias/version', 'alias/version', RUN + '/usr/../proc/version', '/dev/fd/0', '/etc/mtab']) {
      assert.throws(() => fs.readFileSync(p), refused, p);
      assert.throws(() => fs.writeFileSync(p, 'x'), refused, p);
    }
    process.chdir('/proc');
    assert.throws(() => fs.readFileSync('version'), { code: 'ENOENT' });
    assert.strictEqual(fs.readFileSync('loadavg', 'utf8'), ${JSON.stringify(DEFAULT_HOST['/proc/loadavg'])});`);
});

test('the fixture writer refuses a parent that is a link out of the run, and replaces a link itself', (t) => {
  const { run, untouched } = escapes(t);
  for (const p of ['/sys/abs/sentinel', '/sys/abs/new', '/proc/rel/sentinel', '/sys/chain/sentinel', '/sys/machine/tmp/x']) {
    for (const value of ['x', null, { unreadable: true }]) assert.throws(() => writeHost(run, { [p]: value }), /a link leaves the synthetic host/, p);
  }
  untouched();
  writeHost(run, { '/sys/direct': 'inside\n', '/sys/abs': null });
  assert.deepStrictEqual(readHost(run)['/sys/direct'], file('inside\n'));
  assert.ok(!('/sys/abs' in readHost(run)));
  untouched();
  // The link sysfs has stays inside and keeps working.
  writeHost(run, { '/sys/class/thermal/thermal_zone0/cdev0/type': 'other\n' });
  assert.deepStrictEqual(readHost(run)['/sys/class/thermal/cooling_device0/type'], file('other\n'));
});

test('an oracle without a host gets a synthetic boot id and an uptime that advances, and no /sys', (t) => {
  const run = fs.realpathSync(fs.mkdtempSync(path.join(os.tmpdir(), 'host-fs-')));
  t.after(() => fs.rmSync(run, { recursive: true, force: true }));
  const got = isolated(run, `
    const uptime = () => Number(fs.readFileSync('/proc/uptime', 'utf8').trim().split(/\\s+/)[0]), first = uptime();
    await new Promise((r) => setTimeout(r, 300));
    return { boot: fs.readFileSync('/proc/sys/kernel/random/boot_id', 'utf8'), first, passed: uptime() - first, os: os.uptime() - first, sys: fs.readdirSync('/sys') };`, 'isolateOracle(RUN, false)');
  assert.strictEqual(got.boot, DEFAULT_HOST['/proc/sys/kernel/random/boot_id']);
  assert.ok(got.first >= 86400 && got.first < 86410, got.first);
  for (const passed of [got.passed, got.os]) assert.ok(passed >= 0.28 && passed < 10, passed);
  assert.deepStrictEqual(got.sys, []);
  // With a host the seeded tree is left as it is.
  const hosted = tmpRun(t);
  assert.strictEqual(isolated(hosted, "return fs.readFileSync('/proc/uptime', 'utf8');", 'isolateOracle(RUN, true)'), DEFAULT_HOST['/proc/uptime']);
});

const namespaces = spawnSync('unshare', ['--user', '--map-root-user', '--mount', 'true']).status === 0;
test('a confined command sees the synthetic trees as /sys and /proc and cannot undo it', { skip: !namespaces && 'no unprivileged user namespace here' }, (t) => {
  const run = tmpRun(t);
  const sh = (script) => { const [cmd, ...args] = confine(run, ['sh', '-c', script]); return spawnSync(cmd, args, { encoding: 'utf8' }); };
  assert.strictEqual(sh('cat /proc/uptime /proc/sys/kernel/random/boot_id').stdout, DEFAULT_HOST['/proc/uptime'] + DEFAULT_HOST['/proc/sys/kernel/random/boot_id']);
  assert.strictEqual(sh('ls /sys /proc').stdout, '/proc:\nloadavg\nmeminfo\nstat\nsys\nuptime\n\n/sys:\nclass\ndevices\n');
  for (const script of ['cat /proc/version', 'cat /proc/self/status', 'umount /proc', 'ls /sys/kernel']) assert.notStrictEqual(sh(script).status, 0, script);
  sh('printf 9 > /sys/class/hwmon/hwmon1/pwm1');
  assert.deepStrictEqual(readHost(run)['/sys/class/hwmon/hwmon1/pwm1'], file('9'));
  // The command is the spawned process itself, so signals reach it.
  const [cmd, ...args] = confine(run, ['sh', '-c', 'kill -TERM $$']);
  assert.strictEqual(spawnSync(cmd, args).signal, 'SIGTERM');
  fs.rmSync(path.join(run, 'proc'), { recursive: true });
  const failed = sh('echo started');
  assert.ok(failed.status !== 0 && failed.stdout === '', 'the command must not start without its mounts');
});

test('writeHost changes, removes and blocks files, and refuses other paths', (t) => {
  const run = tmpRun(t);
  assert.deepStrictEqual(readHost(run), { ...Object.fromEntries(Object.entries(DEFAULT_HOST).map(([p, text]) => [p, file(text)])),
    '/sys/class/thermal/thermal_zone0/cdev0': { type: 'symlink', target: { utf8: '../cooling_device0' } } });
  writeHost(run, { [TEMP]: { unreadable: true }, '/proc/stat': null });
  assert.throws(() => fs.readFileSync(path.join(run, TEMP)), { code: 'EISDIR' });
  assert.deepStrictEqual(readHost(run)[TEMP], { type: 'dir' });
  assert.ok(!('/proc/stat' in readHost(run)));
  writeHost(run, { [TEMP]: '75000\n' });
  assert.deepStrictEqual(readHost(run)[TEMP], file('75000\n'));
  for (const p of ['/etc/passwd', '/sys/../etc/x', 'sys/x', '/system/x', '/data/db/farming.db', '/sys/', '/sys', '/proc', '/proc/']) assert.throws(() => writeHost(run, { [p]: 'x' }), /not a \/sys or \/proc file/, p);
});

test('the snapshot tells file types and bytes apart', (t) => {
  const run = tmpRun(t), at = path.join(run, 'sys/x');
  const states = [() => fs.writeFileSync(at, Buffer.from([0xff])), () => fs.writeFileSync(at, Buffer.from([0xfe])), () => fs.writeFileSync(at, '\ufffd'), () => fs.writeFileSync(at, '/w=='),
    () => fs.writeFileSync(at, ''), () => fs.mkdirSync(at), () => fs.writeFileSync(at, '<empty directory>'), () => fs.symlinkSync('y', at), () => fs.writeFileSync(at, '-> y'), () => {}];
  const seen = states.map((make) => { make(); const got = JSON.stringify(readHost(run)['/sys/x'] ?? null); fs.rmSync(at, { recursive: true, force: true }); return got; });
  assert.strictEqual(new Set(seen).size, states.length, seen.join('\n'));
  assert.strictEqual(seen[0], '{"type":"file","base64":"/w=="}');
});

test('checkScenario refuses a malformed host or timer, and a host step without a host', () => {
  const step = (s) => ({ id: 's', ...s }), http = (p) => step({ http: { method: 'POST', path: p } });
  for (const host of [true, 1, 'x', null, [], [{}], { '/etc/x': 'x' }, { '/sys': 'x' }, { '/sys': null }, { '/proc': { unreadable: true } }, { [TEMP]: 55000 }, { [TEMP]: true }, { [TEMP]: ['x'] }, { [TEMP]: { unreadable: 1 } }, { [TEMP]: { unreadable: true, also: 1 } }]) {
    assert.throws(() => checkScenario({ host, steps: [] }), /host|not a \/sys or \/proc file/, JSON.stringify(host));
    assert.throws(() => checkScenario({ host: {}, steps: [step({ host })] }), /host|not a \/sys or \/proc file/, JSON.stringify(host));
  }
  for (const timer of [['fan-thermal-safety'], ['valve-once-tick'], { a: 1 }, 1, true, null]) {
    for (const host of [undefined, {}]) assert.throws(() => checkScenario({ host, steps: [step({ timer })] }), /"timer" must be a string/, JSON.stringify(timer));
  }
  for (const timer of ['', 'nope', '_comment', 'constructor', '__proto__', 'fan-thermal-safety ', 'Fan-Thermal-Safety', 'fan-thermal-safety%20', '%66an-thermal-safety', '%2566an-thermal-safety', 'cloud%2Dheartbeat', 'x/../fan-thermal-safety', 'valve-once-tick?x']) {
    for (const host of [undefined, {}]) assert.throws(() => checkScenario({ host, steps: [step({ timer })] }), /not a timer of timers\.json/, timer);
  }
  const hooks = ['fan-thermal-safety', 'cloud-heartbeat', 'valve-once-tick', '%66an-thermal-safety', '%2566an-thermal-safety', 'fan%ff'].map((name) => '/__test/timer/' + name);
  hooks.push('/__test/settle', '/__test', '/__test/', '/%5f_test/timer/cloud-heartbeat', '/%5F%5Ftest%2ftimer%2ffan-thermal-safety', '/%255f_test/timer/fan-thermal-safety', '/%5f_test/timer/%ff', '/%5f_test/timer/%zz',
    '//__test/timer/fan-thermal-safety', '/x/../__test/timer/fan-thermal-safety', '/x/%2e%2e/__test/timer/fan-thermal-safety', '/x%2f..%2f__test/timer/cloud-heartbeat', '/./__test/timer/cloud-heartbeat', '__test/timer/cloud-heartbeat',
    'http://127.0.0.1/__test/timer/fan-thermal-safety', 'HTTP://h:1/%5f_test/timer/cloud-heartbeat', '//h/__test/timer/cloud-heartbeat',
    'http://127.0.0.1:65536/__test/timer/fan-thermal-safety', 'http://127.0.0.1:65536/%5f_test/timer/cloud-heartbeat', 'http://127.0.0.1:65536/x/../__test/timer/fan-thermal-safety', '//127.0.0.1:65536/__test/timer/fan-thermal-safety',
    '/__test/timer/fan-thermal-safety?x=1', '/__test/timer/{{date:+0d}}');
  for (const p of hooks) for (const host of [undefined, {}]) assert.throws(() => checkScenario({ host, steps: [http(p)] }), /must not use the \/__test\/ hooks/, p);
  for (const p of [undefined, null, 1, ['/api/system/fan']]) assert.throws(() => checkScenario({ steps: [http(p)] }), /"http.path" must be a string/);
  const needs = [step({ timer: 'fan-thermal-safety' }), step({ timer: 'cloud-heartbeat' }), step({ host: {} }),
    ...['/api/system/fan', '/api/system/fan/', '/API/system/stats?x=1', '/api/system/fan#x', 'http://127.0.0.1/api/system/fan', 'http://127.0.0.1:65536/api/system/fan', '//h/api/system/fan', '//api/system//fan', '/api/x/../system/fan', '/api/system/%66an', '/api/system/%2566an', '/api%2fsystem/x/%2e%2e/stats', '/api/system/fan?{{date:+0d}}'].map(http)];
  for (const s of needs) {
    assert.throws(() => checkScenario({ steps: [s] }), /needs a "host" object/, JSON.stringify(s));
    checkScenario({ host: {}, steps: [s] });
  }
  checkScenario({ steps: [step({ timer: 'valve-once-tick' }), http('/api/system/features'), http('/api/system/fans'), http('/api/devices?x=/api/system/fan'), http('/api/devices?x=/__test/settle'), http('/api/__test'), ...['/%', '/%ff', '/%2525ff', '/é', '/\ud800', '/a b\\c%5cd'].map(http)] });
});

test('every committed scenario passes checkScenario', () => {
  const all = fs.readdirSync(path.join(HARNESS, 'scenarios'), { recursive: true }).filter((f) => f.endsWith('.json'));
  assert.ok(all.length > 100);
  for (const f of all) checkScenario(JSON.parse(fs.readFileSync(path.join(HARNESS, 'scenarios', f), 'utf8')));
});

const sqlite = require('node:module').isBuiltin('node:sqlite');
test('the recorder refuses before it starts anything', { skip: !sqlite && 'the recorder needs node:sqlite' }, (t) => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'host-fs-'));
  t.after(() => fs.rmSync(dir, { recursive: true, force: true }));
  for (const [i, scenario] of [{ steps: [{ id: 'a', timer: ['fan-thermal-safety'] }] }, { host: true, steps: [] }, { steps: [{ id: 'a', timer: 'fan-thermal-safety' }] },
    ...['fan-thermal-safety', 'cloud-heartbeat'].map((name) => ({ steps: [{ id: 'a', http: { method: 'POST', path: '/__test/timer/' + name } }] })), { steps: [{ id: 'a', timer: '%66an-thermal-safety' }] }].entries()) {
    const from = path.join(dir, i + '.json'), out = path.join(dir, 'out' + i);
    fs.writeFileSync(from, JSON.stringify({ name: 'refused', ...scenario }));
    const r = spawnSync(process.execPath, [path.join(HARNESS, 'record.js'), '--out', out, from], { encoding: 'utf8' });
    assert.strictEqual(r.status, 2, r.stderr);
    assert.match(r.stderr, /"timer" must be|"host" must be|needs a "host" object|must not use the \/__test\/ hooks|not a timer of timers\.json/);
    // Starting a backend creates the seed and logs below run/ first.
    assert.deepStrictEqual(fs.readdirSync(path.join(out, 'run')), []);
  }
});

test('one differing host byte or type fails the step', () => {
  const side = (host) => ({ meta: {}, steps: [{ id: 's', kind: 'timer', host }] });
  const host = (entry) => ({ [POLICY]: entry });
  assert.ok(compare(side(host(file('step_wise'))), side(host(file('step_wise')))).pass);
  for (const other of [file('step_wise\n'), { type: 'dir' }, { type: 'symlink', target: { utf8: 'step_wise' } }, { type: 'file', base64: 'step_wise' }]) {
    const { failures } = compare(side(host(file('step_wise'))), side(host(other))).results[0];
    assert.deepStrictEqual(failures.map((f) => f.area), ['host'], JSON.stringify(other));
  }
  assert.ok(!compare(side(host(file('x'))), side(undefined)).pass);
});
