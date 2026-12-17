'use strict';

// Offline model only. No gateway paths, init actions or recovery calls.
const { test } = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const { execFileSync, spawn, spawnSync } = require('node:child_process');
const { once } = require('node:events');
const scratch = require('./helpers/test-owned-scratch').createTestScratch('osi-shutdown-');

for (const profile of ['2709', '2712']) test(profile + ' schedules unmount before writer stops', () => {
  const root = scratch();
  const base = 'openwrt/package/base-files/files/etc';
  const init = 'conf/full_raspberrypi_bcm27xx_bcm' + profile + '/files/etc/init.d';
  for (const dir of ['etc/init.d', 'etc/rc.d', 'lib/functions']) fs.mkdirSync(path.join(root, dir), { recursive: true });
  fs.writeFileSync(path.join(root, 'lib/functions.sh'), 'list_contains() { [ "$2" = enable ]; }\n');
  for (const name of ['service', 'procd']) fs.writeFileSync(path.join(root, 'lib/functions', name + '.sh'), '');
  assert.match(fs.readFileSync(base + '/inittab', 'utf8'), /::shutdown:\/etc\/init.d\/rcS K shutdown/);
  for (const [name, file] of Object.entries({
    umount: base + '/init.d/umount',
    'osi-identityd': init + '/osi-identityd',
    'node-red': 'feeds/chirpstack-openwrt-feed/apps/node-red/files/node-red.init',
  })) {
    const copy = path.join(root, 'etc/init.d', name);
    fs.copyFileSync(file, copy);
    execFileSync('sh', [base + '/rc.common', copy, 'enable'], { env: { PATH: '/usr/bin:/bin', IPKG_INSTROOT: root } });
  }
  const stops = fs.readdirSync(path.join(root, 'etc/rc.d')).filter(n => n.startsWith('K')).sort();
  assert.deepEqual(stops, ['K90umount', 'K98osi-identityd', 'K99node-red']);
});

const { arm, finish } = require('./helpers/shutdown-marker-model');
// A new volatile run directory represents a new boot.
function boot(root, sync) {
  return arm(root, scratch(), sync);
}

const drained = { closed: true, exited: true, flushed: true };
const fail = () => { throw Object.assign(new Error('simulated sync failure'), { code: 'EIO' }); };

test('clean counts once, interrupted sessions and invalid records stay unknown', () => {
  const root = scratch();
  const first = boot(root);
  assert.deepEqual(first, { prior: 'unknown', armed: true });
  assert.equal(finish(root, first, drained), 'clean');
  assert.equal(boot(root).prior, 'clean');
  assert.equal(boot(root).prior, 'unknown');
  fs.writeFileSync(path.join(root, 'clean'), 'clean');
  assert.equal(boot(root).prior, 'unknown');
});

test('the second caller in a boot cannot touch marker files', () => {
  const root = scratch();
  const run = scratch();
  assert.equal(arm(root, run).armed, true);
  fs.writeFileSync(path.join(root, 'next'), 'in progress');
  assert.deepEqual(arm(root, run), { prior: 'unknown', armed: false, error: 'EEXIST' });
  assert.equal(fs.readFileSync(path.join(root, 'next'), 'utf8'), 'in progress');
});

for (const point of ['unlinkSync', 'renameSync']) test('interruption before ' + point + ' forces unknown once', () => {
  const root = scratch();
  const run = scratch();
  const other = path.join(root, 'next-other');
  fs.writeFileSync(other, 'untouched');
  assert.equal(finish(root, boot(root), drained), 'clean');
  const child = spawnSync(process.execPath, ['-e', `
    const [modulePath, root, run, point] = process.argv.slice(1);
    const { arm, finish } = require(modulePath);
    const fs = require('node:fs');
    fs[point] = () => process.kill(process.pid, 'SIGKILL');
    const session = arm(root, run);
    finish(root, session, { closed: true, exited: true, flushed: true });
  `, require.resolve('./helpers/shutdown-marker-model'), root, run, point], { timeout: 5000 });
  assert.ifError(child.error);
  assert.equal(child.signal, 'SIGKILL', String(child.stderr));
  const leftover = point === 'unlinkSync' ? 'clean' : 'next';
  assert.equal(fs.readFileSync(path.join(root, leftover), 'utf8'), 'clean\n');
  const session = boot(root);
  assert.deepEqual(session, { prior: 'unknown', armed: true });
  assert.equal(finish(root, session, drained), 'clean');
  assert.equal(boot(root).prior, 'clean');
  assert.equal(fs.readFileSync(other, 'utf8'), 'untouched');
});

test('a failed rename discards the stage without publishing clean', t => {
  const root = scratch();
  const session = boot(root);
  const rename = t.mock.method(fs, 'renameSync', fail);
  assert.equal(finish(root, session, drained), 'unknown');
  rename.mock.restore();
  assert.equal(fs.existsSync(path.join(root, 'next')), false);
  assert.equal(boot(root).prior, 'unknown');
});

test('failed arming, incomplete drain or failed sync cannot authorize clean', () => {
  const root = scratch();
  const token = path.join(root, 'clean');
  fs.mkdirSync(token);
  const blocked = boot(root);
  assert.equal(blocked.prior, 'unknown');
  assert.equal(blocked.armed, false);
  assert.equal(finish(root, blocked, drained), 'unknown');
  fs.rmdirSync(token);
  fs.writeFileSync(token, 'clean\n');
  assert.deepEqual(boot(root, fail), { prior: 'unknown', armed: false, error: 'EIO' });
  for (const key of Object.keys(drained)) {
    assert.equal(finish(root, boot(root), { ...drained, [key]: false }), 'unknown');
    assert.equal(boot(root).prior, 'unknown');
  }
  assert.equal(finish(root, boot(root), drained, fail), 'unknown');
  assert.equal(boot(root).prior, 'unknown');
});

test('TERM can return before a final write and exit', { timeout: 10000 }, async t => {
  const root = scratch();
  const session = boot(root);
  const child = spawn(process.execPath, ['-e', `
    process.on('SIGTERM', () => {
      console.log('stopping');
      process.stdin.once('data', () => {
        require('fs').writeFileSync('last-write', 'done', { flush: true });
        process.exit(0);
      });
    });
    process.stdin.resume();
    console.log('ready');
  `], { cwd: root });
  t.after(() => { if (child.exitCode === null) child.kill('SIGKILL'); });
  const exit = once(child, 'exit');
  await once(child.stdout, 'data');
  const stopping = once(child.stdout, 'data');
  child.kill('SIGTERM');
  await stopping;
  assert.equal(finish(root, session, { ...drained, exited: child.exitCode === 0 }), 'unknown');
  assert.equal(fs.existsSync(path.join(root, 'clean')), false);
  child.stdin.end('release');
  assert.deepEqual(await exit, [0, null]);
  assert.equal(fs.readFileSync(path.join(root, 'last-write'), 'utf8'), 'done');
  assert.equal(finish(root, session, drained), 'clean');
});
