'use strict';
// 99_config_chirpstack_ap sets up the first-boot access point. /etc/init.d/boot
// runs it in a subshell after "wifi config" and deletes it only when it exits
// 0, so an exit 0 taken before the radio exists loses the access point for good
// (seen on a Pi 5, where brcmfmac appears after "wifi config"). These tests run
// the real script under the host shell with stand-ins for uci (file-backed,
// staged and committed, refusing an option of a section that does not exist),
// wifi, ip, sleep and logger, and check what the file does in each boot.
//
// Not covered: the image's own ash and uci. The emulator boot tests
// (tools/raspi5/acceptance.py) and a flashed Pi 5 do that.
const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');
const { spawnSync } = require('node:child_process');

const REPO = path.resolve(__dirname, '..');
const PROFILES = ['full_raspberrypi_bcm27xx_bcm2712', 'full_raspberrypi_bcm27xx_bcm2709'];
const SCRIPT = 'files/etc/uci-defaults/99_config_chirpstack_ap';
const REDIRECT = 'files/etc/uci-defaults/59_osi_farm_redirect';
const scriptPath = (profile, script = SCRIPT) => path.join(REPO, 'conf', profile, script);

// uci: state.json holds {committed, staged, calls, failCommit}. A staged value
// of null is a deletion. A list option is its values joined by a space.
const UCI_STUB = `#!${process.execPath}
const fs = require('node:fs');
const file = process.env.OSI_TEST_STATE;
const state = JSON.parse(fs.readFileSync(file, 'utf8'));
const args = process.argv.slice(2).filter((a) => a !== '-q');
const [cmd, arg] = args;
const merged = () => {
  const m = { ...state.committed };
  for (const [k, v] of Object.entries(state.staged)) { if (v === null) delete m[k]; else m[k] = v; }
  return m;
};
const save = () => fs.writeFileSync(file, JSON.stringify(state));
const hasSection = (m, key) => {
  const parts = key.split('.');
  return parts.length < 3 || Object.prototype.hasOwnProperty.call(m, parts.slice(0, 2).join('.'));
};
state.calls.push(args.join(' '));
let code = 0;
if (cmd === 'get') {
  const m = merged();
  if (Object.prototype.hasOwnProperty.call(m, arg)) process.stdout.write(m[arg] + '\\n'); else code = 1;
} else if (cmd === 'set') {
  const i = arg.indexOf('=');
  const key = arg.slice(0, i);
  if (hasSection(merged(), key)) state.staged[key] = arg.slice(i + 1); else code = 1;
} else if (cmd === 'add_list') {
  const i = arg.indexOf('=');
  const key = arg.slice(0, i);
  const m = merged();
  if (hasSection(m, key)) state.staged[key] = m[key] ? m[key] + ' ' + arg.slice(i + 1) : arg.slice(i + 1); else code = 1;
} else if (cmd === 'delete') {
  if (Object.prototype.hasOwnProperty.call(merged(), arg)) state.staged[arg] = null; else code = 1;
} else if (cmd === 'commit') {
  if ((state.failCommit || []).includes(arg) || (!arg && state.failClosingCommit && Object.keys(state.staged).some((key) => key.startsWith('wireless.')))) code = 1;
  else for (const k of Object.keys(state.staged)) {
    if (arg && k.split('.')[0] !== arg) continue;
    if (state.staged[k] === null) delete state.committed[k]; else state.committed[k] = state.staged[k];
    delete state.staged[k];
  }
} else if (cmd === 'revert') {
  for (const k of Object.keys(state.staged)) if (!arg || k.split('.')[0] === arg) delete state.staged[k];
} else {
  code = 2;
}
save();
process.exit(code);
`;

// wifi config: after "wifiAppearsAfter" calls the radio exists, as the image's
// hotplug script would make it. Any other argument is a test failure.
const WIFI_STUB = `#!${process.execPath}
const fs = require('node:fs');
const file = process.env.OSI_TEST_STATE;
const state = JSON.parse(fs.readFileSync(file, 'utf8'));
state.calls.push('wifi ' + process.argv.slice(2).join(' '));
state.wifiCalls = (state.wifiCalls || 0) + 1;
if (process.argv[2] === 'config' && state.wifiAppearsAfter !== null && state.wifiCalls >= state.wifiAppearsAfter) {
  Object.assign(state.committed, state.generated);
}
fs.writeFileSync(file, JSON.stringify(state));
`;

const STOCK_WIRELESS = {
  'wireless.radio0': 'wifi-device',
  'wireless.radio0.disabled': '1',
  'wireless.default_radio0': 'wifi-iface',
  'wireless.default_radio0.device': 'radio0',
  'wireless.default_radio0.network': 'lan',
  'wireless.default_radio0.mode': 'ap',
  'wireless.default_radio0.ssid': 'OpenWrt',
  'wireless.default_radio0.encryption': 'none',
};
const BASE = {
  'firewall.@zone[0]': 'zone',
  'firewall.@zone[0].name': 'lan',
  'firewall.@zone[0].network': 'lan',
};

function fixture({ committed = {}, wifiAppearsAfter = null, eth0 = '00:16:c0:aa:bb:cc', failCommit = [] } = {}) {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'osi-ap-defaults-'));
  const bin = path.join(dir, 'bin');
  fs.mkdirSync(bin);
  const stub = (name, body, mode = 0o755) => fs.writeFileSync(path.join(bin, name), body, { mode });
  stub('uci', UCI_STUB);
  stub('wifi', WIFI_STUB);
  stub('sleep', `#!/bin/sh\necho "$1" >> ${JSON.stringify(path.join(dir, 'sleeps'))}\n`);
  stub('logger', `#!/bin/sh\necho "$*" >> ${JSON.stringify(path.join(dir, 'log'))}\n`);
  stub('ip', eth0
    ? `#!/bin/sh\n[ "$3" = eth0 ] || exit 1\nprintf '2: eth0: <UP>\\n    link/ether ${eth0} brd ff:ff:ff:ff:ff:ff\\n'\n`
    : '#!/bin/sh\nexit 1\n');
  for (const name of ['awk', 'cat']) {
    for (const d of ['/usr/bin', '/bin']) {
      if (fs.existsSync(path.join(d, name))) { fs.symlinkSync(path.join(d, name), path.join(bin, name)); break; }
    }
  }
  const state = path.join(dir, 'state.json');
  fs.writeFileSync(state, JSON.stringify({
    committed: { ...BASE, ...committed },
    staged: {},
    calls: [],
    failCommit,
    wifiAppearsAfter,
    wifiCalls: 0,
    generated: STOCK_WIRELESS,
  }));
  const read = () => JSON.parse(fs.readFileSync(state, 'utf8'));
  return {
    dir,
    read,
    sleeps: () => (fs.existsSync(path.join(dir, 'sleeps')) ? fs.readFileSync(path.join(dir, 'sleeps'), 'utf8').trim().split('\n').length : 0),
    log: () => (fs.existsSync(path.join(dir, 'log')) ? fs.readFileSync(path.join(dir, 'log'), 'utf8') : ''),
    // One boot: the way uci_apply_defaults runs a file, in a subshell, then
    // `uci commit` for whatever the file left staged.
    boot(profile, script = SCRIPT) {
      const run = spawnSync('/bin/sh', ['-c', '( . "$0" ); rc=$?; uci commit; exit $rc', scriptPath(profile, script)], {
        encoding: 'utf8',
        env: { PATH: bin, OSI_TEST_STATE: state },
      });
      return run;
    },
    cleanup: () => fs.rmSync(dir, { recursive: true, force: true }),
  };
}

const writes = (calls) => calls.filter((c) => /^(set|add_list|delete|commit) /.test(c) && !/^commit$/.test(c));
const FIREWALL_ZONE = (committed) => (committed['firewall.@zone[0].network'] || '').split(' ').filter(Boolean);

// The two profiles ship byte-identical files (asserted below), so the
// behaviour is run on the canonical one.
for (const profile of [PROFILES[0]]) {
  test(`${profile}: the radio appears after the first look: the access point is configured in that boot`, () => {
    const f = fixture({ wifiAppearsAfter: 3 });
    try {
      const run = f.boot(profile);
      assert.equal(run.status, 0, run.stderr);
      const { committed, staged, wifiCalls } = f.read();
      assert.deepEqual(staged, {});
      assert.equal(wifiCalls, 3, 'asks wifi config for the radio until it is there');
      assert.ok(f.sleeps() >= 1 && f.sleeps() <= 10, 'waits, and only a bounded number of times');
      assert.equal(committed['wireless.default_radio0.ssid'], 'OSI-OS-aabbcc');
      assert.equal(committed['wireless.default_radio0.network'], 'wwan');
      assert.equal(committed['wireless.default_radio0.encryption'], 'psk2');
      assert.equal(committed['wireless.default_radio0.mode'], 'ap');
      assert.equal('wireless.radio0.disabled' in committed, false, 'the radio is enabled');
      assert.equal(committed['wireless.radio0.country'], 'CH');
      assert.equal(committed['dhcp.wwan.start'], '100');
      assert.doesNotMatch(committed['network.wwan.ipaddr'], /^192\.168\.[01]\./);
      assert.equal(committed['network.wwan.ipaddr'], '192.168.73.1');
      assert.equal(committed['firewall.@zone[0].masq'], '1');
      assert.deepEqual(FIREWALL_ZONE(committed), ['lan', 'wwan']);
    } finally { f.cleanup(); }
  });

  test(`${profile}: no radio in this boot: exits 1 so the file is kept, waits a bounded time, writes nothing`, () => {
    const f = fixture({ wifiAppearsAfter: null });
    try {
      const run = f.boot(profile);
      assert.equal(run.status, 1, run.stderr);
      const state = f.read();
      assert.deepEqual(state.staged, {});
      assert.deepEqual(writes(state.calls), [], 'no set, add_list, delete or config commit');
      assert.ok(state.wifiCalls >= 1 && state.wifiCalls <= 10);
      assert.ok(f.sleeps() <= 10);
      assert.match(f.log(), /next boot/);
      assert.equal(Object.keys(state.committed).some((k) => k.startsWith('wireless')), false);
    } finally { f.cleanup(); }
  });

  test(`${profile}: the retry boot, with the radio generated meanwhile, finishes the job at once`, () => {
    const f = fixture({ wifiAppearsAfter: null });
    try {
      assert.equal(f.boot(profile).status, 1);
      // the hotplug script wrote /etc/config/wireless after the first boot's look
      const state = f.read();
      Object.assign(state.committed, STOCK_WIRELESS);
      fs.writeFileSync(path.join(f.dir, 'state.json'), JSON.stringify(state));
      const wifiBefore = f.read().wifiCalls;
      const run = f.boot(profile);
      assert.equal(run.status, 0, run.stderr);
      assert.equal(f.read().wifiCalls, wifiBefore, 'nothing to wait for');
      assert.equal(f.read().committed['wireless.default_radio0.ssid'], 'OSI-OS-aabbcc');
    } finally { f.cleanup(); }
  });

  test(`${profile}: a configured SSID and its network are left alone`, () => {
    const f = fixture({
      committed: { ...STOCK_WIRELESS, 'wireless.default_radio0.ssid': 'FarmNet', 'wireless.radio0.disabled': '0' },
    });
    try {
      const before = f.read().committed;
      const run = f.boot(profile);
      assert.equal(run.status, 0, run.stderr);
      const state = f.read();
      assert.deepEqual(state.committed, before);
      assert.deepEqual(writes(state.calls), []);
      assert.equal(state.wifiCalls, 0);
    } finally { f.cleanup(); }
  });

  for (const [label, committed] of [
    ['the stock OpenWrt SSID', { ...STOCK_WIRELESS }],
    ['an empty SSID', { ...STOCK_WIRELESS, 'wireless.default_radio0.ssid': '' }],
    ['no SSID option', Object.fromEntries(Object.entries(STOCK_WIRELESS).filter(([k]) => k !== 'wireless.default_radio0.ssid'))],
    ['a radio without the default interface', { 'wireless.radio0': 'wifi-device', 'wireless.radio0.disabled': '1' }],
  ]) {
    test(`${profile}: ${label} is provisioned`, () => {
      const f = fixture({ committed });
      try {
        const run = f.boot(profile);
        assert.equal(run.status, 0, run.stderr);
        const { committed: after, staged } = f.read();
        assert.deepEqual(staged, {});
        assert.equal(after['wireless.default_radio0.ssid'], 'OSI-OS-aabbcc');
        assert.equal(after['wireless.default_radio0.network'], 'wwan');
      } finally { f.cleanup(); }
    });
  }

  test(`${profile}: running the file again changes nothing and lists wwan once`, () => {
    const f = fixture({ committed: STOCK_WIRELESS });
    try {
      assert.equal(f.boot(profile).status, 0);
      const first = f.read().committed;
      const callsBefore = f.read().calls.length;
      assert.equal(f.boot(profile).status, 0);
      const second = f.read();
      assert.deepEqual(second.committed, first);
      assert.deepEqual(writes(second.calls.slice(callsBefore)), []);
      assert.deepEqual(FIREWALL_ZONE(second.committed), ['lan', 'wwan']);
    } finally { f.cleanup(); }
  });

  test(`${profile}: a retry after a run that stopped before the SSID does not list wwan twice`, () => {
    const f = fixture({
      committed: { ...STOCK_WIRELESS, 'firewall.@zone[0].network': 'lan wwan', 'firewall.@zone[0].masq': '1', 'dhcp.wwan': 'dhcp' },
    });
    try {
      const run = f.boot(profile);
      assert.equal(run.status, 0, run.stderr);
      const { committed } = f.read();
      assert.deepEqual(FIREWALL_ZONE(committed), ['lan', 'wwan']);
      assert.equal(committed['wireless.default_radio0.ssid'], 'OSI-OS-aabbcc');
    } finally { f.cleanup(); }
  });

  test(`${profile}: a firewall without a zone is no false success: exit 1, the SSID stays the default`, () => {
    const f = fixture({ committed: STOCK_WIRELESS });
    try {
      const state = f.read();
      for (const k of Object.keys(state.committed)) if (k.startsWith('firewall.')) delete state.committed[k];
      fs.writeFileSync(path.join(f.dir, 'state.json'), JSON.stringify(state));
      const run = f.boot(profile);
      assert.equal(run.status, 1);
      assert.equal(f.read().committed['wireless.default_radio0.ssid'], 'OpenWrt');
      assert.match(f.log(), /next boot/);
    } finally { f.cleanup(); }
  });

  test(`${profile}: retry rewrites wireless after both commits fail and reboot loses staging`, () => {
    const f = fixture({ committed: STOCK_WIRELESS, failCommit: ['wireless'] });
    try {
      const initial = f.read();
      initial.failClosingCommit = true;
      fs.writeFileSync(path.join(f.dir, 'state.json'), JSON.stringify(initial));
      assert.equal(f.boot(profile).status, 1);
      const failed = f.read();
      assert.equal(failed.committed['wireless.default_radio0.ssid'], 'OpenWrt');
      assert.equal(failed.staged['wireless.default_radio0.ssid'], 'OSI-OS-aabbcc');
      failed.staged = {}; // /tmp UCI staging is lost at reboot.
      failed.failCommit = [];
      failed.failClosingCommit = false;
      const callsBefore = failed.calls.length;
      fs.writeFileSync(path.join(f.dir, 'state.json'), JSON.stringify(failed));
      assert.equal(f.boot(profile).status, 0);
      const retried = f.read();
      assert.ok(retried.calls.slice(callsBefore).includes('set wireless.default_radio0.ssid=OSI-OS-aabbcc'));
      assert.deepEqual(retried.staged, {});
      assert.equal(retried.committed['wireless.default_radio0.ssid'], 'OSI-OS-aabbcc');
      assert.equal(retried.committed['wireless.default_radio0.network'], 'wwan');
      assert.equal(retried.committed['wireless.default_radio0.encryption'], 'psk2');
      assert.equal(retried.committed['wireless.default_radio0.mode'], 'ap');
      assert.equal('wireless.radio0.disabled' in retried.committed, false);
      assert.deepEqual(FIREWALL_ZONE(retried.committed), ['lan', 'wwan']);
    } finally { f.cleanup(); }
  });

  test(`${profile}: a wireless commit that fails is no false success: exit 1, and the next boot converges`, () => {
    const f = fixture({ committed: STOCK_WIRELESS, failCommit: ['wireless'] });
    try {
      assert.equal(f.boot(profile).status, 1, 'the file is kept');
      // uci_apply_defaults' closing `uci commit` may persist what the file left
      // staged; either way the next boot must end with one complete setup.
      const state = f.read();
      state.failCommit = [];
      fs.writeFileSync(path.join(f.dir, 'state.json'), JSON.stringify(state));
      assert.equal(f.boot(profile).status, 0);
      const { committed, staged } = f.read();
      assert.deepEqual(staged, {});
      assert.equal(committed['wireless.default_radio0.ssid'], 'OSI-OS-aabbcc');
      assert.equal(committed['wireless.default_radio0.network'], 'wwan');
      assert.deepEqual(FIREWALL_ZONE(committed), ['lan', 'wwan']);
    } finally { f.cleanup(); }
  });

  test(`${profile}: no MAC address for the SSID is a retry, not an SSID ending in a bare dash`, () => {
    const f = fixture({ committed: STOCK_WIRELESS, eth0: '' });
    try {
      const run = f.boot(profile);
      assert.equal(run.status, 1);
      assert.equal(f.read().committed['wireless.default_radio0.ssid'], 'OpenWrt');
    } finally { f.cleanup(); }
  });
}

test('only the stock HTTP redirect changes, and only once', (t) => {
  const key = 'nginx._redirect2ssl.return';
  const stock = '302 https://$host$request_uri';
  const target = '302 http://$host:1880/gui/';
  for (const value of [stock, '301 https://$host$request_uri', undefined]) {
    const committed = value === undefined ? {} : { 'nginx._redirect2ssl': 'server', [key]: value };
    const f = fixture({ committed });
    t.after(f.cleanup);
    const before = f.read().committed;
    const run = f.boot(PROFILES[0], REDIRECT);
    assert.equal(run.status, 0, run.stderr);
    const first = f.read();
    assert.deepEqual(first.committed, value === stock ? { ...before, [key]: target } : before);
    if (value !== stock) assert.deepEqual(writes(first.calls), []);
    assert.equal(f.boot(PROFILES[0], REDIRECT).status, 0);
    assert.deepEqual(f.read().committed, first.committed);
    assert.deepEqual(writes(f.read().calls.slice(first.calls.length)), []);
  }
});

for (const script of [SCRIPT, REDIRECT]) {
  test(`both profiles ship the same ${script}, and it parses under the host shell`, () => {
    assert.deepEqual(fs.readFileSync(scriptPath(PROFILES[0], script)), fs.readFileSync(scriptPath(PROFILES[1], script)));
    const syntax = spawnSync('sh', ['-n', scriptPath(PROFILES[0], script)], { encoding: 'utf8' });
    assert.equal(syntax.status, 0, syntax.stderr);
  });
}

test('the file keeps what the ordering relies on: the SSID is the last option set', () => {
  const lines = fs.readFileSync(scriptPath(PROFILES[0]), 'utf8').split('\n');
  const last = lines.filter((l) => /^\s+"?wireless\.default_radio0\./.test(l)).pop();
  assert.match(last, /wireless\.default_radio0\.ssid=/);
});

// netifd tries the radio once at start and then gives up. The hook runs when
// the radio is registered, so it is the place for the second try.
test('a radio that appears after netifd gave up is started, any other state is left alone', (t) => {
  const hook = fs.readFileSync(path.join(REPO, 'openwrt/package/network/config/wifi-scripts/files/etc/hotplug.d/ieee80211/10-wifi-detect'), 'utf8')
    .replaceAll('/sbin/wifi ', 'wifi ');
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'osi-wifi-hook-'));
  t.after(() => fs.rmSync(dir, { recursive: true, force: true }));
  const stub = (name, body) => fs.writeFileSync(path.join(dir, name), body, { mode: 0o755 });
  stub('wifi', '#!/bin/sh\necho "wifi $*"\n');
  stub('ubus', `#!/bin/sh\n[ "$*" = '-S call network.wireless status {"device":"radio0"}' ] && [ -n "$STATUS" ] && echo "$STATUS"\n`);
  stub('jsonfilter', `#!${process.execPath}
const keys = process.argv.at(-1).split('.').slice(1);
const value = keys.reduce((v, k) => v?.[k], JSON.parse(require('node:fs').readFileSync(0, 'utf8') || '{}'));
if (value === undefined) process.exit(1);
console.log(String(value));
`);
  const calls = (state, ACTION = 'add') => {
    const STATUS = state ? JSON.stringify({ radio0: { up: false, disabled: false, ...state } }) : '';
    const run = spawnSync('/bin/sh', ['-c', hook], { env: { PATH: `${dir}:/usr/bin:/bin`, ACTION, STATUS }, encoding: 'utf8' });
    assert.equal(run.stderr, '');
    return run.stdout.trim().split('\n').filter(Boolean);
  };
  assert.deepEqual(calls({ retry_setup_failed: true }), ['wifi config', 'wifi up radio0']);
  assert.deepEqual(calls({ retry_setup_failed: false, up: true }), ['wifi config'], 'radio in time');
  assert.deepEqual(calls({ retry_setup_failed: false, disabled: true }), ['wifi config'], 'switched off on purpose');
  assert.deepEqual(calls(null), ['wifi config'], 'netifd is not running yet');
  assert.deepEqual(calls({ retry_setup_failed: true }, 'remove'), []);
});
