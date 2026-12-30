'use strict';
const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const os = require('node:os');
const {spawnSync} = require('node:child_process');
const root = path.resolve(__dirname, '..');
const src = fs.readFileSync(path.join(root, 'deploy.sh'), 'utf8');
const stock = "config watchcat\n\toption period '6h'\n\toption mode 'ping_reboot'\n\toption pinghosts '8.8.8.8'\n\toption forcedelay '30'\n";
const base = 'conf/full_raspberrypi_bcm27xx_bcm2712/files';
const blank = base + '/etc/config/watchcat';

test('both images ship an inactive default', () => {
  const body = fs.readFileSync(path.join(root, blank), 'utf8');
  assert.match(body, /^#[^\n]+\n$/);
  assert.equal(body, fs.readFileSync(path.join(root, blank.replace('2712','2709')), 'utf8'));
});

function fixture(t, mode) {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'boot-defaults-'));
  t.after(() => fs.rmSync(dir, {recursive:true, force:true}));
  for (const p of ['etc/init.d','etc/config','etc/rc.d','usr/bin','usr/libexec','root']) fs.mkdirSync(path.join(dir,p), {recursive:true});
  const conf = path.join(dir,'etc/config/watchcat');
  fs.writeFileSync(conf, stock);
  fs.writeFileSync(path.join(dir,'etc/init.d/watchcat'), '#!/bin/sh\ncase "$1" in\nenabled) test "$MODE" != disabled;;\nstop) echo stop >>calls; touch stopped;;\nesac\n', {mode:0o755});
  fs.writeFileSync(path.join(dir,'usr/bin/watchcat.sh'), 'fake');
  function run(action) {
    const chunk = src.slice(src.indexOf('install_clock_floor()'),src.indexOf('# End boot defaults'));
    assert.match(chunk, /install_clock_floor\(\)/);
    const shell = src.slice(src.indexOf('fetch() {'),src.indexOf('publish_bootstrap_receipt()')).replace('file_sha256() {','actual_sha() {') +
      src.slice(src.indexOf('fetch_required() {'),src.indexOf('# The hotplug hook')) +
      chunk.replaceAll(/=(\/(?:etc|usr|root)\/)/g, '='+dir+'$1')
        .replaceAll('"$init" enable &&', 'service_stub enable &&')
        .replaceAll('"$init" start', 'service_stub start')
        .replaceAll('"$init" running', 'service_stub running');
    assert.ok(shell.includes('config='+dir+'/etc/config/watchcat'));
    assert.ok(shell.includes('helper='+dir+'/usr/libexec/osi-clock-floor'));
    const res = spawnSync('/bin/sh',['-eu','-c', shell + '\n' + fs.readFileSync(path.join(__dirname,'helpers/boot-defaults.sh'),'utf8') + '\n' + action],
      {cwd:dir,encoding:'utf8',env:{...process.env,MODE:mode,BASE:root,DEPLOY_OFFLINE_MODE:mode==='offline'?'1':'0'}});
    assert.equal(res.status,0,res.stderr);
    return res;
  }
  return {dir,conf,run};
}

for (const mode of ['online','offline']) test(mode+' installs and starts the clock at the expected positions', t => {
  const {dir,run} = fixture(t, mode);
  run('install_clock_floor');
  for (const name of ['usr/libexec/osi-clock-floor','etc/init.d/osi-clock-floor']) {
    assert.deepEqual(fs.readFileSync(path.join(dir,name)), fs.readFileSync(path.join(root,base,name)));
  }
  assert.equal(fs.readFileSync(path.join(dir,'calls'),'utf8').trim(), 'enable\nstart\nrunning');
});

test('only factory instance stops, backup retained and second apply harmless', t => {
  const {dir,conf,run} = fixture(t, 'stock');
  run('update_watchcat');
  assert.equal(fs.readFileSync(conf,'utf8'),fs.readFileSync(path.join(root,blank),'utf8'));
  assert.equal(fs.readFileSync(path.join(dir,'root/watchcat.factory'),'utf8'),stock);
  run('update_watchcat');
  assert.equal(fs.readFileSync(path.join(dir,'calls'),'utf8'),'stop\n');
});
test('a deploy cut while it saves the factory rule leaves no half copy', t => {
  const {dir,conf,run} = fixture(t, 'stock');
  run('cat() { [ $# -eq 1 ] || { command cat; return; }; head -c 20 "$1"; return 1; }; if update_watchcat; then exit 7; fi');
  assert.deepEqual(fs.readdirSync(path.join(dir,'root')), []);
  assert.equal(fs.readFileSync(conf,'utf8'), stock);
});

test('half a copy from an earlier deploy is replaced and the rule is changed', t => {
  const {dir,conf,run} = fixture(t, 'stock');
  const backup = path.join(dir,'root/watchcat.factory');
  fs.writeFileSync(backup, stock.slice(0,40));
  run('update_watchcat');
  assert.equal(fs.readFileSync(backup,'utf8'), stock);
  assert.deepEqual(fs.readdirSync(path.join(dir,'root')), ['watchcat.factory']);
  assert.equal(fs.readFileSync(conf,'utf8'), fs.readFileSync(path.join(root,blank),'utf8'));
});

for (const mode of ['custom','hardlink','disabled','pending','extra','unknown','modified','link','interrupted','uci-error']) {
  test(mode+' leaves the rule and service alone', t => {
    const {dir,conf,run} = fixture(t,mode);
    if (mode==='hardlink') fs.linkSync(conf,conf+'.second');
    if (mode==='custom') fs.appendFileSync(conf,'# site\n');
    if (mode==='link') { fs.renameSync(conf,conf+'.orig'); fs.symlinkSync(conf+'.orig',conf); }
    const before = fs.readFileSync(conf);
    run('if update_watchcat; then exit 7; fi');
    assert.deepEqual(fs.readFileSync(conf),before);
    assert.equal(fs.existsSync(path.join(dir,'calls')),false);
  });
}

test('interruption after publication reports a still active rule without stopping it blindly', t => {
  const {dir,conf,run} = fixture(t,'stock');
  fs.copyFileSync(path.join(root,blank),conf);
  run('if update_watchcat; then exit 7; fi');
  assert.equal(fs.existsSync(path.join(dir,'calls')),false);
});

test('deploy warns in its closing report when a step cannot be completed', () => {
  const tail = src.slice(src.indexOf('\ninstall_tailscale_init\n'));
  assert.match(tail,/if ! install_clock_floor; then\s+boot_warning="WARN/);
  assert.match(tail,/if ! update_watchcat; then\s+boot_warning="\$boot_warning WARN/);
  assert.match(tail,/Deploy complete[^\n]*\n.*echo "  \$boot_warning" >&2/);
});

test('an explicit site target is kept with one neutral message', t => {
  const {dir,conf,run} = fixture(t,'site');
  const site = stock.replace('8.8.8.8','192.0.2.1');
  fs.writeFileSync(conf,site);
  const result = run('update_watchcat');
  assert.equal(result.stdout.trim(), 'Watchcat: kept site rule');
  assert.equal(result.stderr,'');
  assert.equal(fs.readFileSync(conf,'utf8'),site);
  assert.equal(fs.existsSync(path.join(dir,'calls')),false);
});
