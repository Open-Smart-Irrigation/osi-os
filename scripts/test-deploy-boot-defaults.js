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
        .replaceAll('/proc/net/tcp', dir+'/tcp')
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

const broker08 = 'log_dest syslog\n\nlistener 1883 \nallow_anonymous true\n';
const broker09 = `log_dest syslog

# The broker stays up while Node-RED restarts. Its persistent MQTT session
# retains QoS 1 uplinks in memory; disk persistence is a separate concern.
persistence false
# Per client: 60 s at 6 uplinks/s = 360 messages. The byte cap also leaves
# room for 360 integration envelopes of 16 KiB each, with bounded memory.
max_queued_messages 1000
max_queued_bytes 16777216

listener 1883\x20
allow_anonymous true
`;
const inside = body => body.replace('listener 1883 ', 'listener 1883 127.0.0.1');

test('both images ship only the broker listener change and deploy calls it once', () => {
  for (const board of ['2712','2709']) {
    const file = path.join(root, base.replace('2712',board), 'etc/mosquitto/mosquitto.conf');
    assert.equal(fs.readFileSync(file,'utf8'),inside(broker09));
  }
  const end = src.slice(src.indexOf('\nif ! update_watchcat; then'),src.indexOf('=== Deploy complete'));
  const call = end.slice(end.indexOf('\nif [ "$PROBE_OK"'),end.indexOf('\nfi\n',end.indexOf('\nif [ "$PROBE_OK"'))+4);
  const said = (probe,status) => spawnSync('/bin/sh',['-euc','PROBE_OK='+probe+'\nupdate_mosquitto_listener() { echo called; return '+status+'; }'+call],{encoding:'utf8'}).stdout;
  assert.equal(said('0',0),'called\n');
  assert.match(said('0',1),/^called\nMessage broker left as it is: the check or the change failed\..*\n$/);
  // The new flows must be there for good before the broker changes.
  for (const probe of ['unverified','1','0 health_recorded=0']) assert.match(said(probe,0),/^Message broker left as it is: .* not confirmed yet\. Run the update again\.\n$/);
  assert.equal(src.match(/^ *update_mosquitto_listener(?! *\()/gm).length,1);
});

// Lines of /proc/net/tcp and /proc/net/tcp6: local address, remote address, state (01 is connected).
const loop4 = '0100007F', loop6 = '00000000000000000000000001000000', mapped = '0000000000000000FFFF0000';
const own = {tcp: [`${loop4}:075B ${loop4}:C350 01`, `00000000:075B 00000000:0000 0A`, `0F0200C0:075B 010200C0:C351 06`, `0F0200C0:0016 010200C0:C352 01`, `0F0200C0:C353 020200C0:075B 01`],
  tcp6: [`${loop6}:075B ${loop6}:C353 01`, `${mapped}${loop4}:075B ${mapped}${loop4}:C354 01`]};
const outside = {'other-ipv4': ['tcp', `0F0200C0:075B 010200C0:C350 01`], 'other-ipv6': ['tcp6', `B80D0120000000000000000001000000:075B B80D0120000000000000000002000000:C350 01`],
  'other-mapped': ['tcp6', `${mapped}0F0200C0:075B ${mapped}010200C0:C350 01`]};

function brokerFixture(t, mode, body) {
  const {dir,run} = fixture(t,mode);
  for (const name of ['tcp','tcp6']) {
    const rows = own[name].concat(outside[mode] && outside[mode][0] === name ? outside[mode][1] : []);
    if (mode !== 'no-'+name) fs.writeFileSync(path.join(dir,name), ['  sl  local_address rem_address   st', ...rows.map((row,i) => `   ${i}: ${row} 00000000:00000000`)].join('\n')+'\n');
  }
  const folder = path.join(dir,'etc/mosquitto');
  fs.mkdirSync(folder);
  const file = path.join(folder,'mosquitto.conf');
  fs.writeFileSync(file,body);
  if (mode === 'link') {
    fs.renameSync(file,file+'.orig');
    fs.symlinkSync(file+'.orig',file);
  }
  const failing = mode === 'publish-error' ? 'publish_boot_file() { return 1; }\n' : '';
  return {file, apply: (before = '') => run(failing+before+'update_mosquitto_listener || echo failed')};
}

for (const [version,body] of [['0.8',broker08],['0.9.0',broker09]]) {
  test('broker '+version+' keeps all other bytes and a second deploy leaves the file alone', t => {
    const {file,apply} = brokerFixture(t,'stock',body);
    // A power cut in an earlier deploy can leave a second link to the old file.
    fs.linkSync(file,file+'.tmp-1.previous');
    assert.match(apply().stdout,/^Message broker: changed\. From the next restart of the gateway [^\n]*\n$/);
    assert.equal(fs.readFileSync(file,'utf8'),inside(body));
    assert.equal(fs.statSync(file).mode & 0o777,0o644);
    const inode = fs.statSync(file).ino;
    const again = apply();
    assert.equal(again.stdout+again.stderr,'');
    assert.equal(fs.statSync(file).ino,inode);
  });
}

test('broker file edited while the new one is prepared or installed keeps the edit', t => {
  const {file,apply} = brokerFixture(t,'stock',broker09);
  const edit = `echo '# site' >>"$config"`;
  for (const during of [`sed() { command sed "$@"; ${edit}; }\n`, `node() { [ "$1" != - ] || ${edit}; command node "$@"; }\n`]) {
    fs.writeFileSync(file,broker09);
    assert.equal(apply(during).stdout,'failed\n');
    assert.equal(fs.readFileSync(file,'utf8'),broker09+'# site\n');
    assert.deepEqual(fs.readdirSync(path.dirname(file)),['mosquitto.conf']);
  }
});

const reasons = {
  site: /^Message broker left as it is: this gateway has its own broker setting\. .*\n$/,
  device: /^Message broker left as it is: another device or program uses it .* run the update again\.\n$/,
  failed: /^failed\n$/,
};
for (const [mode,reason] of Object.entries({
  site:'site', link:'site', missing:'site', 'use-uci':'site', unset:'site', pending:'site',
  'other-ipv4':'device', 'other-ipv6':'device', 'other-mapped':'device',
  'uci-error':'failed', 'no-tcp':'failed', 'no-tcp6':'failed', 'no-awk':'failed', 'write-error':'failed', corrupt:'failed', 'publish-error':'failed',
})) {
  test('broker '+mode+' leaves the file alone, says why and leaves nothing behind', t => {
    const body = mode === 'site' ? broker09+'# site\n' : broker09;
    const {file,apply} = brokerFixture(t,mode,body);
    if (mode === 'missing') fs.unlinkSync(file);
    const state = () => mode === 'missing' ? fs.existsSync(file) : [fs.lstatSync(file).ino, fs.readFileSync(file,'utf8')];
    const before = state();
    assert.match(apply().stdout,reasons[reason]);
    assert.deepEqual(state(),before);
    assert.equal(fs.readdirSync(path.dirname(file)).some(name => /\.conf\.(?!orig)/.test(name)),false);
  });
}
