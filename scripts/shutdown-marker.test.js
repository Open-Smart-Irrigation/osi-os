'use strict';

// Offline model only. No gateway paths, init actions or recovery calls.
const { test } = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const { execFileSync, spawn } = require('node:child_process');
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

// A clean token is consumed before admission. Its absence means unknown.
// A failed directory sync must never grant admission, even after unlink.
function syncDir(root) {
  const fd = fs.openSync(root, 'r');
  try { fs.fsyncSync(fd); } finally { fs.closeSync(fd); }
}

function arm(root, sync = syncDir) {
  const token = path.join(root, 'clean');
  try {
    let prior = 'unknown';
    try {
      if (fs.lstatSync(token).isFile() && fs.readFileSync(token, 'utf8') === 'clean\n') prior = 'clean';
      fs.unlinkSync(token);
    } catch (error) {
      if (error.code !== 'ENOENT') throw error;
    }
    // Only a completed rename publishes a token. Discard an interrupted write.
    fs.rmSync(path.join(root, 'next'), { force: true });
    // Exercise writability even when the previous token was missing.
    const probe = fs.mkdtempSync(path.join(root, 'probe-'));
    fs.rmdirSync(probe);
    sync(root);
    return { prior, armed: true };
  } catch (error) {
    return { prior: 'unknown', armed: false, error: error.code };
  }
}

function finish(root, session, fence, sync = syncDir) {
  if (!session.armed || !fence.closed || !fence.exited || !fence.flushed) return 'unknown';
  const token = path.join(root, 'clean');
  const stage = path.join(root, 'next');
  let published = false;
  try {
    fs.writeFileSync(stage, 'clean\n', { flush: true, flag: 'wx' });
    fs.renameSync(stage, token);
    published = true;
    sync(root);
    return 'clean';
  } catch (error) {
    try { fs.rmSync(published ? token : stage, { force: true }); } catch (cleanup) {
      process.emitWarning('Marker cleanup failed: ' + cleanup.code);
    }
    return 'unknown';
  }
}

const drained = { closed: true, exited: true, flushed: true };
const fail = () => { throw Object.assign(new Error('simulated sync failure'), { code: 'EIO' }); };

test('clean counts once, interrupted sessions and invalid records stay unknown', () => {
  const root = scratch();
  const first = arm(root);
  assert.deepEqual(first, { prior: 'unknown', armed: true });
  assert.equal(finish(root, first, drained), 'clean');
  assert.equal(arm(root).prior, 'clean');
  assert.equal(arm(root).prior, 'unknown');
  fs.writeFileSync(path.join(root, 'clean'), 'clean');
  assert.equal(arm(root).prior, 'unknown');
});

test('a staged token left by a crash cannot prevent the next clean shutdown', () => {
  const root = scratch();
  const stage = path.join(root, 'next');
  fs.writeFileSync(stage, 'clean\n');
  const session = arm(root);
  assert.equal(session.prior, 'unknown');
  assert.equal(finish(root, session, drained), 'clean');
  assert.equal(arm(root).prior, 'clean');
});

test('a failed rename discards the stage without publishing clean', t => {
  const root = scratch();
  const session = arm(root);
  const rename = t.mock.method(fs, 'renameSync', fail);
  assert.equal(finish(root, session, drained), 'unknown');
  rename.mock.restore();
  assert.equal(fs.existsSync(path.join(root, 'next')), false);
  assert.equal(arm(root).prior, 'unknown');
});

test('failed arming, incomplete drain or failed sync cannot authorize clean', () => {
  const root = scratch();
  const token = path.join(root, 'clean');
  fs.mkdirSync(token);
  const blocked = arm(root);
  assert.equal(blocked.prior, 'unknown');
  assert.equal(blocked.armed, false);
  assert.equal(finish(root, blocked, drained), 'unknown');
  fs.rmdirSync(token);
  fs.writeFileSync(token, 'clean\n');
  assert.deepEqual(arm(root, fail), { prior: 'unknown', armed: false, error: 'EIO' });
  for (const key of Object.keys(drained)) {
    assert.equal(finish(root, arm(root), { ...drained, [key]: false }), 'unknown');
    assert.equal(arm(root).prior, 'unknown');
  }
  assert.equal(finish(root, arm(root), drained, fail), 'unknown');
  assert.equal(arm(root).prior, 'unknown');
});

test('TERM can return before a final write and exit', { timeout: 10000 }, async t => {
  const root = scratch();
  const session = arm(root);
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
