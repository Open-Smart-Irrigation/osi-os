'use strict';
const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const os = require('node:os');
const { spawnSync } = require('node:child_process');
const root = path.join(__dirname, '..');
const deploy = fs.readFileSync(path.join(root, 'deploy.sh'), 'utf8');
const page = profile => fs.readFileSync(path.join(root,
  'conf/full_raspberrypi_bcm27xx_bcm' + profile, 'files/etc/nginx/conf.d/luci.locations'), 'utf8');
// 60_nginx-luci-support from the 4.9.0 package.
const block = `
location /ubus {
        ubus_interpreter;
        ubus_socket_path /var/run/ubus/ubus.sock;
        ubus_parallel_req 2;
}
`;

test('both images preserve the package page and first boot leaves it alone', () => {
  const fixed = page(2712);
  assert.equal(page(2709), fixed);
  assert.match(fixed, /^# .*ubus/);
  assert.doesNotMatch(fixed, /ubus_interpreter/);
  assert.equal(require('node:crypto').createHash('sha256').update(fixed.slice(fixed.indexOf('\n') + 1)).digest('hex'),
    '486cb54f1b0471c9a00507104bfeff8b2b85294ef506cf83eb6619d3e78dffb0');
});

test('page step runs under lock before activation and repeats the warning at the end', () => {
  const start = deploy.indexOf('# page defaults begin');
  assert.ok(start > deploy.indexOf('take_deploy_lock || exit 1') && start > deploy.indexOf('early_disk_check || exit 1'));
  assert.ok(start < deploy.indexOf('run_schema_migration || exit 1'));
  assert.match(deploy.slice(deploy.indexOf('=== Deploy complete. ===')), /\$page_warning/);
});

for (const scenario of ['stock', 'fixed', 'fixed interrupted', 'baseline unavailable', 'baseline refused', 'custom', 'link', 'duplicate', 'fixed duplicate', 'other master',
  'dump refused', 'flush refused', 'changed master', 'test refused', 'signal refused', 'fifth', 'old response', 'restore refused', 'no response', 'unhealthy']) {
  test('page defaults / ' + scenario, t => {
    const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'page-'));
    t.after(() => fs.rmSync(dir, { recursive: true, force: true }));
    const fixed = page(2712);
    const old = fixed.slice(fixed.indexOf('\n') + 1) + block;
    const file = path.join(dir, 'luci.locations');
    const initial = scenario.startsWith('fixed') ? fixed : scenario === 'custom' ? old + '# local\n' : old;
    if (scenario === 'link') fs.symlinkSync('target', file);
    fs.writeFileSync(file, initial);
    fs.chmodSync(file, 0o640);
    const originalInode = fs.statSync(file).ino;
    const leftover = path.join(dir, '.page.abcdef');
    if (scenario === 'fixed interrupted') fs.mkdirSync(leftover, { mode: 0o700 });
    const source = deploy.match(/# page defaults begin([\s\S]+?)# page defaults end/)[1];
    const sha = deploy.match(/file_sha256\(\) \{[^]*?\n\}/)[0];
    const script = `set -eu
${sha}
nginx() {
  echo "$*" >>calls
  case "$1" in
    -T) [ "$CASE" != "dump refused" ] || return 1
        echo "# configuration file $PWD/luci.locations:"; cat luci.locations
        case "$CASE" in *duplicate*) echo 'location /other { ubus_interpreter; }';; esac;;
    -t) if [ "$CASE" = "changed master" ]; then echo other >proc/12345/cmdline; fi
        if grep -q '^signal ' calls; then
          cmp luci.locations original && [ "$CASE" != 'restore refused' ]
        else cmp luci.locations expected && [ "$CASE" != 'test refused' ]; fi;;
    *) exit 6;;
  esac
}
fsync() {
  cmp -s luci.locations original || return 9 # both files reach the disk before the swap
  for name; do echo "flush $(basename "$name")" >>calls; done
  [ "$CASE" != 'flush refused' ]
}
kill() { echo "signal $*" >>calls; [ "$CASE" != 'signal refused' ]; }
sleep() { echo "sleep $*" >>calls; }
curl() {
  echo "$*" >>calls
  case "$*" in
    */ubus) case "$CASE" in
        fifth) if [ "$(grep -c '/ubus$' calls)" -lt 5 ]; then echo 200; else echo 404; fi;;
        'old response'|'restore refused'|'fixed interrupted') echo 200;;
        'no response'|unhealthy) return 7;;
        *) echo 404;;
      esac;;
    */) if ! grep -q '^-t ' calls; then
          cmp -s luci.locations original || return 8
          case "$CASE" in
            'baseline unavailable') return 7;;
            'baseline refused') echo 403;;
            fifth) echo 302;;
            *) echo 200;;
          esac
        else [ "$CASE" != unhealthy ] && echo 200; fi;;
    *) exit 7;;
  esac
}
${source.replaceAll('/etc/nginx/conf.d/luci.locations', dir + '/luci.locations')
    .replaceAll('/var/run/nginx.pid', dir + '/pid').replaceAll('/proc/', dir + '/proc/')
    .replaceAll('/usr/sbin/nginx -', 'nginx -')}
echo "continued $page_warning"`;
    fs.writeFileSync(path.join(dir, 'original'), old);
    fs.writeFileSync(path.join(dir, 'expected'), fixed);
    fs.writeFileSync(path.join(dir, 'pid'), '12345\n');
    fs.mkdirSync(path.join(dir, 'proc/12345'), { recursive: true });
    fs.writeFileSync(path.join(dir, 'proc/12345/cmdline'), scenario === 'other master' ? 'other' :
      'nginx: master process /usr/sbin/nginx -c /etc/nginx/uci.conf -g daemon off;\0');
    fs.writeFileSync(path.join(dir, 'calls'), '');
    const r = spawnSync('/bin/sh', ['-c', script], { cwd: dir, encoding: 'utf8', env: { PATH: process.env.PATH, CASE: scenario } });
    const calls = fs.readFileSync(path.join(dir, 'calls'), 'utf8');
    assert.equal(r.status, scenario === 'unhealthy' ? 1 : 0, r.stderr + calls);
    assert.equal(fs.readFileSync(file, 'utf8'), ['stock', 'fifth'].includes(scenario) ? fixed : initial);
    assert.equal(fs.statSync(file).mode & 0o777, 0o640);
    const interrupted = scenario === 'fixed interrupted';
    assert.deepEqual(fs.readdirSync(dir).filter(name => name.startsWith('.page.')), interrupted ? ['.page.abcdef'] : []);
    if (interrupted) assert.ok(r.stderr.includes(leftover), r.stderr);
    assert.equal(fs.lstatSync(file).isSymbolicLink(), scenario === 'link');
    const restored = ['old response', 'no response', 'unhealthy', 'restore refused'].includes(scenario);
    const probes = restored ? 15 : scenario === 'fifth' ? 5 : scenario === 'stock' ? 1 : 0;
    const signals = Number(probes > 0 || scenario === 'signal refused') + Number(restored && scenario !== 'restore refused');
    assert.equal((calls.match(/^signal -HUP 12345$/gm) || []).length, signals, calls);
    assert.equal((calls.match(/^-t -c \/etc\/nginx\/uci.conf -g daemon off;$/gm) || []).length,
      restored ? 2 : Number(signals > 0 || ['test refused', 'changed master'].includes(scenario)), calls);
    if (restored) {
      const tail = calls.slice(calls.lastIndexOf('-t -c')).trim().split('\n');
      assert.match(tail[0], /^-t -c /);
      if (scenario !== 'restore refused') assert.equal(tail[1], 'signal -HUP 12345');
      assert.match(tail.at(-1), /https:\/\/127\.0\.0\.1\/$/);
    }
    const fixedProbe = ['fixed', 'fixed interrupted'].includes(scenario);
    const baseline = probes || ['baseline unavailable', 'baseline refused', 'flush refused', 'test refused', 'changed master', 'signal refused'].includes(scenario);
    const flushed = probes || ['flush refused', 'test refused', 'changed master', 'signal refused'].includes(scenario);
    assert.deepEqual(calls.match(/^flush .+$/gm), flushed ? ['flush old', 'flush new'] : null, calls);
    const recovery = restored || ['test refused', 'changed master', 'signal refused'].includes(scenario);
    assert.equal((calls.match(/https:\/\/127\.0\.0\.1\/$/gm) || []).length, Number(!!baseline) + Number(recovery), calls);
    if (fixedProbe || scenario.startsWith('baseline')) {
      assert.doesNotMatch(calls, /^-t |^signal /m);
      assert.equal(fs.statSync(file).ino, originalInode);
    }
    if (probes) assert.equal((calls.match(/^sleep 1$/gm) || []).length, probes);
    if (scenario === 'unhealthy') assert.doesNotMatch(r.stdout, /continued/);
    else if (['stock', 'fifth', 'fixed'].includes(scenario)) assert.match(r.stdout, /continued \n$/);
    else assert.match(r.stdout, /continued WARN/);
    assert.equal((calls.match(/https:\/\/127\.0\.0\.1\/ubus$/gm) || []).length, fixedProbe ? 1 : probes, calls);
  });
}
