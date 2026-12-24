'use strict';
// Start-up of a card that carries a farm imported from 0.9: the state check in
// osi-import-state.sh, its guard in every init script, the /etc/uci-defaults
// scripts and stage A in osi-bootstrap.
//
// The real scripts run on a scratch root. Their absolute paths are rewritten
// to it, and uci, procd, curl, pgrep, jsonfilter and the services are
// stand-ins. No service of this machine is asked or started.
//
// Not covered: the image's own uci, procd, firewall and radio, and the real
// check-copy and provision_import of osi-edge. The emulator boot and a real
// gateway do that.
//
// OSI_TEST_SH names another shell and OSI_TEST_PATH another tool folder, to run
// the same tests with BusyBox.
const test = require('node:test');
const assert = require('node:assert/strict');
const crypto = require('node:crypto');
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');
const { spawn, spawnSync } = require('node:child_process');

const REPO = path.resolve(__dirname, '..');
const SHELL = process.env.OSI_TEST_SH || '/bin/sh';
const TOOLS = process.env.OSI_TEST_PATH || '/usr/bin:/bin';
const OVERLAY = path.join(REPO, 'conf/full_raspberrypi_bcm27xx_bcm2712/files');
const PI4 = path.join(REPO, 'conf/full_raspberrypi_bcm27xx_bcm2711/files');
const FEED = path.join(REPO, 'feeds/chirpstack-openwrt-feed/chirpstack');
const EDGE_INIT = path.join(REPO, 'edge/package/files/etc/init.d/osi-edge');
const HELD_LINE = 'OSI_IMPORT REFUSED hold_state_invalid';

const EUI = '0016C001F1000001';
const OTHER_EUI = '0016C001F1000002';
const UUID = (n) => `11111111-2222-4333-8444-${String(n).padStart(12, '0')}`;
const IDS = ['APP_SENSORS', 'APP_ACTUATORS', 'APP_FIELD_TESTER', 'PROFILE_KIWI', 'PROFILE_STREGA', 'PROFILE_STREGA_GEN2',
  'PROFILE_LSN50', 'PROFILE_CLOVER', 'PROFILE_RAK10701', 'PROFILE_S2120', 'PROFILE_LORAIN', 'PROFILE_UC512', 'PROFILE_SDI12']
  .map((name) => `CHIRPSTACK_${name}`);
const ENV_LINES = ['CHIRPSTACK_API_URL=http://localhost:8080', 'CHIRPSTACK_API_KEY=synthetic-key', ...IDS.map((id, n) => `${id}=${UUID(n)}`)];

// uci: ROOT/uci.values has one key=value line per option. A write named in
// uci.fail ("set wireless.radio0") fails, and so does an option of a section
// that does not exist. In awk, because the scripts call it often.
const UCI_STUB = `#!/bin/sh
cd "$OSI_TEST_ROOT" || exit 2
[ "$1" = -q ] && shift
one() {
	CMD="$1" ARG="$2" LC_ALL=C awk '
		BEGIN {
			cmd = ENVIRON["CMD"]; arg = ENVIRON["ARG"]
			at = index(arg, "="); key = at ? substr(arg, 1, at - 1) : arg; value = at ? substr(arg, at + 1) : ""
			split(key, part, "."); section = part[1] "." part[2]
			while ((getline line < "uci.fail") > 0) if (line == cmd " " key) failing = 1
			while ((getline line < "uci.values") > 0) {
				at = index(line, "="); name = substr(line, 1, at - 1)
				order[++n] = name; all[name] = substr(line, at + 1)
			}
			close("uci.values")
			if (cmd == "get") { if (!(key in all)) exit 1; print all[key]; exit 0 }
			print cmd " " key >> "uci.writes"
			if (failing) exit 1
			if (cmd == "commit") exit 0
			if (cmd == "delete") { if (!(key in all)) exit 1; delete all[key] }
			else if (cmd == "set" || cmd == "add_list") {
				if (key != section && !(section in all)) exit 1
				if (!(key in all)) order[++n] = key
				all[key] = (cmd == "add_list" && all[key] != "") ? all[key] " " value : value
			} else exit 2
			printf "" > "uci.values"
			for (i = 1; i <= n; i++) if (order[i] in all) print order[i] "=" all[order[i]] > "uci.values"
			exit 0
		}'
}
case "$1" in
batch) while read -r cmd arg; do [ -z "$cmd" ] || one "$cmd" "$arg"; done; exit 0 ;;
*) one "$1" "$2" ;;
esac
`;

const STOCK_UCI = {
  'system.@system[0]': 'system', 'system.@system[0].hostname': 'OpenWrt', 'system.@system[0].timezone': 'UTC', 'system.@system[0].zonename': 'UTC',
  'network.lan': 'interface', 'network.lan.proto': 'static', 'network.lan.ipaddr': '192.168.1.1', 'network.lan.netmask': '255.255.255.0',
  'dhcp.lan': 'dhcp', 'dhcp.lan.start': '100', 'dhcp.lan.limit': '150', 'dhcp.lan.leasetime': '12h',
  'firewall.@zone[0]': 'zone', 'firewall.@zone[0].name': 'lan', 'firewall.@zone[0].network': 'lan',
  'firewall.@zone[0].input': 'ACCEPT', 'firewall.@zone[0].output': 'ACCEPT', 'firewall.@zone[0].forward': 'ACCEPT',
  'firewall.@zone[1]': 'zone', 'firewall.@zone[1].name': 'wan', 'firewall.@zone[1].network': 'wan wan6',
  'firewall.@zone[1].input': 'REJECT', 'firewall.@zone[1].output': 'ACCEPT', 'firewall.@zone[1].forward': 'REJECT', 'firewall.@zone[1].masq': '1',
  'wireless.radio0': 'wifi-device', 'wireless.radio0.band': '5g',
  'wireless.default_radio0': 'wifi-iface', 'wireless.default_radio0.ssid': 'OpenWrt', 'wireless.default_radio0.network': 'lan', 'wireless.default_radio0.disabled': '1',
  'osi-server.cloud': 'osi_server', 'osi-server.cloud.device_eui': EUI, 'osi-server.cloud.device_eui_source': 'concentratord-runtime',
  'osi-server.cloud.device_eui_confidence': 'authoritative', 'osi-server.cloud.firmware_version': '0.9.0',
  'osi-server.cloud.server_host': 'cloud.example.invalid', 'osi-server.cloud.weather_provider_default': 'meteoswiss',
  'chirpstack-concentratord.@global[0]': 'global', 'chirpstack-concentratord.@global[0].enabled': '1', 'chirpstack-concentratord.@global[0].chipset': 'sx1302',
  'chirpstack-concentratord.@sx1302[0]': 'sx1302', 'chirpstack-concentratord.@sx1302[0].gateway_id': EUI,
  'chirpstack-concentratord.@sx1301[0]': 'sx1301',
  'chirpstack.@api[0]': 'api', 'chirpstack.@api[0].secret': 'synthetic-secret',
};

const LIB = 'usr/libexec/osi-import-state.sh';
const SETTINGS_MIN = ['system.hostname=chirpstack-00aabb', 'system.timezone=CET-1CEST,M3.5.0,M10.5.0/3', 'lan.proto=dhcp'];
const SETTINGS_AP = ['system.hostname=chirpstack-00aabb', 'system.timezone=CET-1CEST,M3.5.0,M10.5.0/3', 'system.zonename=Europe/Zurich',
  'lan.proto=static', 'lan.address=192.168.10.2', 'lan.prefix=23', 'lan.gateway=192.168.10.1', 'lan.dns=192.168.10.1 192.168.10.3', 'lan.dhcp_server=off',
  'wifi.role=access_point', 'wifi.ssid= Hof #1 = "ä" ', 'wifi.encryption=psk2', "wifi.key=a=b 'c' $d #e \\", 'wifi.country=CH', 'wifi.proto=static',
  'wifi.address=192.168.0.1', 'wifi.prefix=24', 'wifi.dhcp_server=on', 'wifi.dhcp_start=10', 'wifi.dhcp_limit=50', 'wifi.dhcp_leasetime=2h'];
const SETTINGS_CLIENT = [...SETTINGS_MIN, 'wifi.role=client', 'wifi.ssid=Uplink', 'wifi.encryption=sae-mixed+ccmp', 'wifi.key=synthetic-pass', 'wifi.proto=dhcp'];

// rewrite: every absolute path a script names, moved under root.
const rewrite = (text, root) => text
  .replace(/^#!.*\n/, '')
  .replace(/local root="\$\{1:-\}"/, `local root="\${1:-${root}}"`)
  .replace(/(^|[\s"'=<>(;:])(\/(?:etc|data|srv|sys|var|opt|dev\/kmsg|lib\/functions|usr\/libexec|usr\/bin\/osi-edge|usr\/bin\/gateway-id\.sh))(?=[\s/"'$;:)]|$)/gm, `$1${root}$2`);

class Card {
  constructor(state = 'none', uci = {}) {
    this.root = fs.mkdtempSync(path.join(process.env.OSI_TEST_SCRATCH || os.tmpdir(), 'osi-import-startup-'));
    for (const dir of ['etc/uci-defaults', 'etc/init.d', 'data/db', 'srv/node-red', 'proc', 'dev', 'usr/libexec', 'usr/bin', 'bin', 'sys/class/net/eth0', 'var/etc']) {
      fs.mkdirSync(path.join(this.root, dir), { recursive: true });
    }
    this.write('proc/cmdline', `console=tty1 root=/dev/mmcblk0p2${state === 'none' ? '' : ' osi.import=1'}\n`);
    this.write('sys/class/net/eth0/address', '02:00:00:00:aa:bb\n');
    this.setValues({ ...STOCK_UCI, ...uci });
    this.write('uci.writes', '');
    this.fail();
    this.install(path.join(OVERLAY, LIB), LIB);
    this.bin('uci', UCI_STUB);
    this.bin('logger', '#!/bin/sh\nshift\necho "$*" >>"$OSI_TEST_ROOT/log"\n');
    this.bin('sleep', '#!/bin/sh\nexit 0\n');
    this.bin('sync', '#!/bin/sh\nexit 0\n');
    this.bin('wifi', '#!/bin/sh\necho "wifi $*" >>"$OSI_TEST_ROOT/calls"\n');
    this.bin('ip', '#!/bin/sh\necho "    link/ether 02:00:00:00:aa:bb brd ff:ff:ff:ff:ff:ff"\n');
    this.setState(state);
  }

  file(name) { return path.join(this.root, name); }
  has(name) { return fs.existsSync(this.file(name)); }
  write(name, text, mode = 0o644) { fs.writeFileSync(this.file(name), text, { mode }); }
  read(name) { return this.has(name) ? fs.readFileSync(this.file(name), 'utf8') : ''; }
  bin(name, text) { this.write(`bin/${name}`, text, 0o755); }
  install(from, name) { this.write(name, rewrite(fs.readFileSync(from, 'utf8'), this.root), 0o755); }
  setValues(values) { this.write('uci.values', Object.entries(values).map(([k, v]) => `${k}=${v}\n`).join('')); }
  values() { return Object.fromEntries(this.lines('uci.values').map((l) => [l.slice(0, l.indexOf('=')), l.slice(l.indexOf('=') + 1)])); }
  uciWrites() { return this.lines('uci.writes'); }
  fail(...calls) { this.write('uci.fail', calls.map((c) => `${c}\n`).join('')); }
  lines(name) { return this.read(name).split('\n').filter(Boolean); }
  cleanup() { fs.rmSync(this.root, { recursive: true, force: true }); }

  setState(state) {
    if (state === 'none') return;
    fs.mkdirSync(this.file('data/osi-import'), { recursive: true });
    const manifest = { ready: 'manifest', checked: 'manifest.checked' }[state] || 'manifest.started';
    this.write(`data/osi-import/${manifest}`, JSON.stringify({ gatewayEui: EUI, boardFact: { macSuffix: '00AABB', source: 'hostname' } }));
    if (state !== 'confirmed') this.write('etc/osi-import.hold', '');
    if (['ready', 'checked', 'started', 'invalid'].includes(state)) this.write('data/db/farming.db.osi-recovery', '');
    if (state === 'invalid') this.write('data/osi-import/manifest', '{}');
    if (['held', 'confirmed'].includes(state)) this.write('etc/osi-bootstrap.done', '');
    this.write('srv/node-red/.chirpstack.env', `${ENV_LINES.join('\n')}\n`);
    this.write('data/db/farming.db', 'synthetic farm');
    if (['ready', 'checked', 'started'].includes(state)) {
      this.write('data/osi-import/chirpstack-0.9.sqlite', 'synthetic');
      this.write('data/osi-import/settings', `${SETTINGS_MIN.join('\n')}\n`, 0o600);
    }
  }

  options(env = {}) {
    return { encoding: 'utf8', cwd: this.root, env: { PATH: `${this.file('bin')}:${TOOLS}`, OSI_TEST_ROOT: this.root, ...env } };
  }
  sh(script, env = {}) { return spawnSync(SHELL, ['-c', script], this.options(env)); }
  state() { return this.sh(`. ${this.root}/${LIB}; osi_import_state`).stdout.trim(); }

  // The loop of OpenWrt's init.d/boot over /etc/uci-defaults.
  applyDefaults(env = {}) {
    return this.sh(`cd "$OSI_TEST_ROOT/etc/uci-defaults" || exit 0
for file in $(ls); do ( . "./$(basename $file)" ) && rm -f "$file"; done; uci commit`, env);
  }
  defaults(...names) {
    for (const name of names) this.install(path.join(OVERLAY, 'etc/uci-defaults', name), `etc/uci-defaults/${name}`);
  }
}

const withCard = (state, uci, body) => {
  const card = new Card(state, uci);
  try { return body(card); } finally { card.cleanup(); }
};
const STATES = ['none', 'ready', 'checked', 'started', 'held', 'confirmed', 'invalid'];

// ---------------------------------------------------------------- the state

test('state: the seven synthetic cards are what they are called', () => {
  for (const state of STATES) withCard(state, {}, (card) => assert.equal(card.state(), state));
});

test('state: every combination of holds, manifest names, folder and boot word', () => {
  withCard('none', {}, (card) => {
    const cases = [];
    const put = (root, name, kind) => {
      const file = path.join(root, name);
      if (kind === 'file') fs.writeFileSync(file, '');
      if (kind === 'link') fs.symlinkSync('/nonexistent-target', file);
      if (kind === 'folder') fs.mkdirSync(file);
    };
    const kinds = ['absent', 'file', 'link', 'folder'];
    for (const hold of kinds) for (const recovery of kinds) for (let names = 0; names < 8; names += 1) {
      for (const folder of [true, false]) for (const marked of [true, false]) {
        if (!folder && names) continue;
        const root = card.file(`m${cases.length}`);
        for (const dir of ['etc', 'data/db', 'proc', 'srv/node-red']) fs.mkdirSync(path.join(root, dir), { recursive: true });
        if (folder) fs.mkdirSync(path.join(root, 'data/osi-import'));
        put(root, 'proc/cmdline', 'file');
        fs.writeFileSync(path.join(root, 'proc/cmdline'), marked ? 'quiet osi.import=1\n' : 'quiet osi.import=10 xosi.import=1\n');
        put(root, 'etc/osi-import.hold', hold);
        put(root, 'data/db/farming.db.osi-recovery', recovery);
        fs.writeFileSync(path.join(root, 'etc/osi-bootstrap.done'), '');
        fs.writeFileSync(path.join(root, 'srv/node-red/.chirpstack.env'), ENV_LINES.join('\n'));
        ['manifest', 'manifest.checked', 'manifest.started'].forEach((name, bit) => {
          if (names & (1 << bit)) put(root, `data/osi-import/${name}`, 'file');
        });
        // DESIGN.md 5.1, written out again.
        let want = 'invalid';
        if (hold === 'absent' && !folder && !marked) want = 'none';
        if (hold === 'file' && recovery === 'file') want = { 1: 'ready', 2: 'checked', 4: 'started' }[names] || 'invalid';
        if (hold === 'file' && recovery === 'absent' && names === 4) want = 'held';
        if (hold === 'absent' && recovery === 'absent' && names === 4) want = 'confirmed';
        cases.push({ want, label: `hold=${hold} recovery=${recovery} names=${names} folder=${folder} marked=${marked}` });
      }
    }
    const run = card.sh(`. ./${LIB}; i=0; while [ "$i" -lt ${cases.length} ]; do osi_import_state "$OSI_TEST_ROOT/m$i"; i=$((i + 1)); done`);
    const got = run.stdout.trim().split('\n');
    assert.equal(got.length, cases.length, run.stderr);
    cases.forEach(({ want, label }, i) => assert.equal(got[i], want, label));
    assert.deepEqual([...new Set(got)].sort(), [...STATES].sort());
  });
});

test('state: held needs the stamp, the key and each of the 13 IDs exactly once', () => {
  withCard('held', {}, (card) => {
    const env = (lines) => { card.write('srv/node-red/.chirpstack.env', `${lines.join('\n')}\n`); return card.state(); };
    assert.equal(env(['# a comment', '', ...ENV_LINES.map((l) => ` ${l.replace('=', ' = "')}" \r`)]), 'held', 'spaces, quotes and CR as Node-RED reads them');
    for (const line of ENV_LINES.slice(1)) {
      const name = line.split('=')[0];
      const others = ENV_LINES.filter((l) => l !== line);
      assert.equal(env(others), 'invalid', `${name} missing`);
      assert.equal(env([...others, `${name}=`]), 'invalid', `${name} empty`);
      assert.equal(env([...others, `#${line}`]), 'invalid', `${name} commented out`);
      assert.equal(env([...ENV_LINES, line]), 'invalid', `${name} twice`);
    }
    assert.equal(env(ENV_LINES.map((l) => l.replace(UUID(3), 'not-an-id'))), 'invalid');
    assert.equal(env(ENV_LINES), 'held');
    fs.rmSync(card.file('etc/osi-bootstrap.done'));
    assert.equal(card.state(), 'invalid', 'no stamp');
  });
});

test('state: what cannot be read is invalid, not absent', { skip: process.getuid() === 0 && 'root reads everything' }, () => {
  withCard('held', {}, (card) => {
    // Without the search bit the folder still lists its names, but no name can
    // be read. That is how a damaged entry looks.
    fs.chmodSync(card.file('etc'), 0o444);
    try { assert.equal(card.state(), 'invalid'); } finally { fs.chmodSync(card.file('etc'), 0o755); }
    assert.equal(card.state(), 'held');
  });
  withCard('none', {}, (card) => {
    fs.rmSync(card.file('proc/cmdline'));
    assert.equal(card.state(), 'invalid');
  });
});

// ----------------------------------------------------------------- the guard

const ALLOWED = {
  transmit: ['none', 'confirmed'],
  profiles: ['none', 'confirmed'],
  identityd: ['none', 'confirmed'],
  concentratord: ['none', 'confirmed'],
  chirpstack: ['none', 'held', 'confirmed'],
  edge: ['none', 'held', 'confirmed'],
};
const STAGE_A_ALLOWS = ['concentratord', 'chirpstack'];

test('guard: each class starts in its states only; the stage A word adds two classes in "started"', () => {
  for (const state of STATES) withCard(state, {}, (card) => {
    for (const [name, states] of Object.entries(ALLOWED)) for (const flag of ['', '0', '1']) {
      card.write('log', '');
      const run = card.sh(`. ./${LIB}; osi_import_allows ${name}`, flag ? { OSI_IMPORT_STAGE_A: flag } : {});
      const want = states.includes(state) || (state === 'started' && flag === '1' && STAGE_A_ALLOWS.includes(name));
      assert.equal(run.status, want ? 0 : 1, `${name} in ${state}, flag "${flag}"`);
      if (want) assert.deepEqual(card.lines('log'), []);
      else if (state === 'invalid') assert.deepEqual(card.lines('log'), [`osi-import ${HELD_LINE}`]);
      else assert.doesNotMatch(card.read('log'), /OSI_IMPORT/);
    }
  });
});

// Upstream packages without an OSI guard. They are in the feed so that it stays
// upstream plus OSI, and no OSI image may select them. A profile that wants one
// needs the guard in its init script first.
const UNGUARDED = ['chirpstack-concentratord-target-dragino-lps8n', 'chirpstack-rest-api'];

const feedInits = () => fs.readdirSync(FEED, { recursive: true })
  .filter((name) => name.endsWith('.init') && !UNGUARDED.includes(name.split(path.sep)[0])).sort()
  .map((name) => {
    const base = path.basename(name);
    let kind = 'chirpstack';
    if (base.includes('device-profiles')) kind = 'profiles';
    else if (base.includes('concentratord')) kind = 'concentratord';
    else if (/forwarder|mesh/.test(base)) kind = 'transmit';
    return { name, kind, file: path.join(FEED, name) };
  });

// rc.common in short: source the script, then call the action.
const RC = `USE_PROCD=
procd_open_instance() { echo "open $NAME" >>"$OSI_TEST_ROOT/calls"; }
procd_close_instance() { :; }
procd_set_param() { :; }
stop() { :; }
. "$OSI_TEST_ROOT/init"
configuration() { :; }
[ -z "$USE_PROCD" ] || start() { start_service "$@"; }
[ "$ACTION" != reload ] || { reload_service; exit; }
start`;

test('guard: it is the first statement of every ChirpStack, radio and forwarder init script', () => {
  const inits = feedInits();
  assert.equal(inits.length, 19);
  assert.deepEqual([...new Set(inits.map((i) => i.kind))].sort(), ['chirpstack', 'concentratord', 'profiles', 'transmit']);
  const check = (file, kind, start) => {
    const text = fs.readFileSync(file, 'utf8');
    const lines = text.slice(text.indexOf(`\n${start}() {\n`)).split('\n').slice(2, 5).map((l) => l.trim());
    assert.deepEqual(lines, ['if [ -f /usr/libexec/osi-import-state.sh ]; then', '. /usr/libexec/osi-import-state.sh', `osi_import_allows ${kind} || return 1`], file);
  };
  for (const { file, kind } of inits) check(file, kind, kind === 'profiles' ? 'start' : 'start_service');
  for (const files of [OVERLAY, PI4]) check(path.join(files, 'etc/init.d/osi-identityd'), 'identityd', 'start_service');
});

test('guard: a feed package without it is in neither image', () => {
  const selected = (text, name) => new RegExp(`^CONFIG_PACKAGE_${name}=[ym]$`, 'm').test(text);
  assert.equal(selected('CONFIG_PACKAGE_chirpstack-rest-api=y\n', 'chirpstack-rest-api'), true);
  for (const files of [OVERLAY, PI4]) {
    const config = fs.readFileSync(path.join(files, '../.config'), 'utf8');
    assert.equal(selected(config, 'chirpstack-concentratord-target-rpi'), true, files);
    for (const name of UNGUARDED) {
      assert.ok(fs.existsSync(path.join(FEED, name, 'Makefile')), name);
      assert.equal(selected(config, name), false, `${name} in ${files}`);
    }
  }
});

for (const { name, kind, file } of [...feedInits(), { name: 'osi-identityd', kind: 'identityd', file: path.join(OVERLAY, 'etc/init.d/osi-identityd') }]) {
  test(`guard: ${name} opens an instance only where ${kind} may start, by start and by reload`, () => {
    for (const state of STATES) withCard(state, {}, (card) => {
      card.install(file, 'init');
      card.bin('cmp', '#!/bin/sh\nexit 1\n');
      card.bin('cp', '#!/bin/sh\nexit 0\n');
      card.bin('chirpstack', '#!/bin/sh\necho "open import" >>"$OSI_TEST_ROOT/calls"\n');
      // Each package has its own configuration name.
      const values = card.values();
      for (const slot of ['', '-slot1', '-slot2', '-mesh']) for (const pkg of ['concentratord', 'gateway-mesh', 'mqtt-forwarder', 'udp-forwarder']) {
        values[`chirpstack-${pkg}${slot}.@global[0].enabled`] = '1';
      }
      card.setValues(values);
      for (const action of fs.readFileSync(file, 'utf8').includes('reload_service()') ? ['start', 'reload'] : ['start']) {
        card.write('calls', '');
        const run = card.sh(RC, { NAME: name, ACTION: action });
        // A recovery hold keeps osi-identityd off by itself.
        const want = ALLOWED[kind].includes(state);
        assert.equal(card.lines('calls').length, want ? 1 : 0, `${action} in ${state}: ${run.stderr}`);
      }
    });
  });
}

test('guard: a feed without the state library starts as before, and still honours the hold', () => {
  const { file } = feedInits().find((i) => i.name.endsWith('chirpstack-mqtt-forwarder.init'));
  for (const hold of [false, true]) withCard('none', { 'chirpstack-mqtt-forwarder.@global[0].enabled': '1' }, (card) => {
    fs.rmSync(card.file(LIB));
    if (hold) card.write('etc/osi-import.hold', '');
    card.install(file, 'init');
    card.sh(RC, { NAME: 'forwarder' });
    assert.equal(card.lines('calls').length, hold ? 0 : 1);
  });
});

test('concentratord: only stage A leaves the copied gateway_id out, and only on an SX1302', () => {
  const run = (chipset, env) => withCard('none', {}, (card) => {
    card.install(path.join(FEED, 'chirpstack-concentratord/files/chirpstack-concentratord.sh'), 'functions');
    card.write('functions', card.read('functions').replace(/^\. .*functions\.sh$/m, ''));
    card.bin('cp', '#!/bin/sh\nexit 0\n');
    const out = card.sh(`config_load() { :; }
config_foreach() { "$1" cfg "$3"; }
config_get() {
	case "$3" in
	chipset) eval "$1=${chipset}" ;;
	gateway_id) eval "$1=${EUI}" ;;
	*) eval "$1=\\"\${4:-x}\\"" ;;
	esac
}
. ./functions
configure chirpstack-concentratord`, env);
    const toml = card.read('var/etc/chirpstack-concentratord/concentratord.toml');
    assert.match(toml, /region="x"/, out.stderr);
    return /gateway_id="0016C001F1000001"/.test(toml);
  });
  assert.equal(run('sx1302', {}), true);
  assert.equal(run('sx1302', { OSI_IMPORT_STAGE_A: '0' }), true);
  assert.equal(run('sx1302', { OSI_IMPORT_STAGE_A: '1' }), false);
  assert.equal(run('sx1301', { OSI_IMPORT_STAGE_A: '1' }), true);
});

test('SX1302 beacon: stage A clears a previous region and normal startup restores it', () => {
  withCard('none', {}, (card) => {
    card.install(path.join(FEED, 'chirpstack-concentratord/files/chirpstack-concentratord.sh'), 'functions');
    card.write('functions', card.read('functions').replace(/^\. .*functions\.sh$/m, ''));
    const examples = 'etc/chirpstack-concentratord/sx1302/examples';
    fs.mkdirSync(card.file(examples), { recursive: true });
    const beacon = '[gateway.beacon]\nfrequencies=[869525000]\n';
    card.write(examples + '/region_eu868.toml', beacon);
    card.write(examples + '/channels_eu868.toml', '# channels\n');
    const generate = (env) => {
      const out = card.sh(`config_load() { :; }
config_foreach() { "$1" cfg "$3"; }
config_get() {
  case "$3" in
    chipset) chipset=sx1302 ;;
    region) region=EU868 ;;
    channel_plan) channel_plan=eu868 ;;
    gnss) gnss=1 ;;
    gnss_dev_path) gnss_dev_path=/dev/ttyS0 ;;
  esac
}
. ./functions
configure chirpstack-concentratord`, env);
      assert.equal(out.status, 0, out.stderr);
      const dir = 'var/etc/chirpstack-concentratord';
      assert.match(card.read(dir + '/concentratord.toml'), /"GNSS"/);
      assert.match(card.read(dir + '/concentratord.toml'), /gnss_dev_path="\/dev\/ttyS0"/);
      assert.equal(card.read(dir + '/channels.toml'), '# channels\n');
      return fs.readFileSync(card.file(dir + '/region.toml'), 'utf8');
    };
    assert.equal(generate({}), beacon);
    assert.equal(generate({ OSI_IMPORT_STAGE_A: '1' }), '');
    assert.equal(generate({}), beacon);
  });
});

// The generator as upstream has it at 17670764c, made from OSI's file by taking
// the two stage A places out. The hash proves that nothing else differs.
const GENERATOR = path.join(FEED, 'chirpstack-concentratord/files/chirpstack-concentratord.sh');
const UPSTREAM_GENERATOR_SHA256 = 'acf508888f6bd8daea4ef65c69616bdeeacb23f1292d89ce0308665120cf0118';
const upstreamGenerator = () => {
  let text = fs.readFileSync(GENERATOR, 'utf8');
  for (const [ours, theirs] of [
    [/\t# Stage A of an import reads the EUI[^]*?\n(\tif \[ "\$gateway_id" != "" \]) && \[ "\$\{OSI_IMPORT_STAGE_A:-\}" != "1" \]; then\n/, '$1; then\n'],
    [/\t# Stage A reads the EUI only\.[^]*?\telse\n\t(\tcp [^\n]*\n)\tfi\n/, '$1'],
  ]) {
    assert.match(text, ours);
    text = text.replace(ours, theirs);
  }
  return text;
};

test('concentratord: a normal start writes what upstream writes, and stage A differs in two places only', () => {
  const upstream = upstreamGenerator();
  assert.equal(crypto.createHash('sha256').update(upstream).digest('hex'), UPSTREAM_GENERATOR_SHA256);
  const options = {
    model: 'rak_5146', region: 'EU868', channel_plan: 'eu868', gnss: '1', usb: '0', gateway_id: EUI, antenna_gain: '2', stats_interval: '45s',
    event_bind: 'ipc:///tmp/concentratord_event', command_bind: 'ipc:///tmp/concentratord_command',
    sx1301_reset_pin: '5', sx1301_reset_chip: '/dev/gpiochip1', sx1302_reset_pin: '17', sx1302_reset_chip: '/dev/gpiochip2',
    sx1302_power_en_pin: '18', sx1302_power_en_chip: '/dev/gpiochip3', sx1261_reset_pin: '5', sx1261_reset_chip: '/dev/gpiochip4',
    com_dev_path: '/dev/spidev0.0', i2c_dev_path: '/dev/i2c-1', gnss_dev_path: '/dev/ttyS0',
  };
  const generate = (text, chipset, values, env = {}) => withCard('none', {}, (card) => {
    const dir = `etc/chirpstack-concentratord/${chipset}/examples`;
    fs.mkdirSync(card.file(dir), { recursive: true });
    card.write(`${dir}/region_eu868.toml`, '[gateway.beacon]\nfrequencies=[869525000]\n');
    card.write(`${dir}/channels_eu868.toml`, '# channels\n');
    card.write('functions', rewrite(text, card.root).replace(/^\. .*functions\.sh$/m, ''));
    const run = card.sh(`config_load() { :; }
config_foreach() { "$1" cfg "$3"; }
config_get() {
	case "$3" in
	chipset) eval "$1=${chipset}" ;;
${Object.entries(values).map(([key, value]) => `	${key}) eval "$1='${value}'" ;;`).join('\n')}
	*) eval "$1=\\"\${4:-}\\"" ;;
	esac
}
. ./functions
configure chirpstack-concentratord`, env);
    assert.equal(run.status, 0, run.stderr);
    const out = card.file('var/etc/chirpstack-concentratord');
    return Object.fromEntries(fs.readdirSync(out).sort().map((name) => [name, fs.readFileSync(path.join(out, name), 'utf8')]));
  });
  const ours = fs.readFileSync(GENERATOR, 'utf8');
  const bare = { model: 'rak_2287', region: 'EU868', channel_plan: 'eu868' };
  for (const chipset of ['sx1301', 'sx1302', '2g4']) for (const values of [options, bare]) for (const env of [{}, { OSI_IMPORT_STAGE_A: '0' }]) {
    assert.deepEqual(generate(ours, chipset, values, env), generate(upstream, chipset, values), chipset);
  }
  const normal = generate(upstream, 'sx1302', options);
  assert.match(normal['concentratord.toml'], /sx1302_reset_chip="\/dev\/gpiochip2"/);
  assert.deepEqual(Object.keys(normal), ['channels.toml', 'concentratord.toml', 'region.toml']);
  assert.deepEqual(generate(ours, 'sx1302', options, { OSI_IMPORT_STAGE_A: '1' }), {
    ...normal, 'concentratord.toml': normal['concentratord.toml'].replace(`gateway_id="${EUI}"\n`, ''), 'region.toml': '',
  });
});

// ------------------------------------------------------- the check at S10

const CHECK = '00_osi_import_check';
const CHECK_CODES = ['region_unsupported', 'manifest_invalid', 'file_mismatch', 'schema_mismatch', 'integrity_failed', 'uuid_missing', 'uuid_mismatch',
  'recovery_active', 'eui_mismatch', 'water_pending', 'valve_uncertain', 'exception_unapproved', 'hold_state_invalid', 'internal_error'];

// The stand-in for osi-edge gets a clean environment, so it finds its answer
// by its own path.
const checkCopy = (card, out, rc) => {
  card.write('usr/bin/osi-edge', `#!/bin/sh
root=\${0%/usr/bin/osi-edge}
echo "$*" >>"$root/calls"
env >"$root/check-env"
echo 'free text with ${EUI}' >&2
cat "$root/answer"
exit ${rc}
`, 0o755);
  card.write('answer', out);
  card.write('dev/kmsg', '');
  card.write('calls', '');
};

test('check: it runs before every other file in /etc/uci-defaults, in both profiles', () => {
  for (const files of [OVERLAY, PI4]) assert.equal(fs.readdirSync(path.join(files, 'etc/uci-defaults')).sort()[0], CHECK);
  const feed = fs.readdirSync(path.join(REPO, 'feeds/chirpstack-openwrt-feed'), { recursive: true }).map((f) => path.basename(f));
  assert.deepEqual(feed.filter((f) => /^00/.test(f)), []);
});

test('check: a pass renames the manifest, writes the line to the kernel log and removes the script', () => {
  withCard('ready', {}, (card) => {
    checkCopy(card, 'OSI_IMPORT CHECK_COPY OK\n', 0);
    card.defaults(CHECK);
    const before = card.read('data/osi-import/manifest');
    card.applyDefaults({ OSI_EDGE_DATA_ROOT: '/somewhere/else' });
    assert.equal(card.state(), 'checked');
    assert.equal(card.read('data/osi-import/manifest.checked'), before);
    assert.equal(card.read('dev/kmsg'), 'OSI_IMPORT CHECK_COPY OK\n');
    assert.deepEqual(card.lines('calls'), ['provision check-copy /']);
    assert.doesNotMatch(card.read('check-env'), /OSI_/, 'no inherited host override');
    assert.equal(card.has(`etc/uci-defaults/${CHECK}`), false);
  });
});

test('check: a refusal keeps the card "ready" and the script for the next boot, which can pass', () => {
  const cases = CHECK_CODES.map((code) => [`OSI_IMPORT REFUSED ${code}\n`, 1, code]);
  cases.push(
    ['', 0, 'internal_error'], ['', 1, 'internal_error'], ['', 2, 'internal_error'],
    ['OSI_IMPORT CHECK_COPY OK\n', 1, 'internal_error'],
    ['OSI_IMPORT CHECK_COPY OK\nOSI_IMPORT CHECK_COPY OK\n', 0, 'internal_error'],
    ['OSI_IMPORT REFUSED water_pending\n', 0, 'internal_error'],
    ['OSI_IMPORT REFUSED board_mismatch\n', 1, 'internal_error'],
    [`OSI_IMPORT REFUSED water_pending ${EUI}\n`, 1, 'internal_error'],
    ['OSI_IMPORT REFUSED water_pending\nOSI_IMPORT REFUSED uuid_missing\n', 1, 'internal_error'],
  );
  for (const [out, rc, code] of cases) withCard('ready', {}, (card) => {
    checkCopy(card, out, rc);
    card.defaults(CHECK);
    card.applyDefaults();
    assert.equal(card.read('dev/kmsg'), `OSI_IMPORT REFUSED ${code}\n`, JSON.stringify([out, rc]));
    assert.equal(card.state(), 'ready');
    assert.equal(card.has(`etc/uci-defaults/${CHECK}`), true);
    checkCopy(card, 'OSI_IMPORT CHECK_COPY OK\n', 0);
    card.applyDefaults();
    assert.equal(card.state(), 'checked');
  });
});

test('check: no osi-edge, or a rename that fails, is internal_error', () => {
  withCard('ready', {}, (card) => {
    card.write('dev/kmsg', '');
    card.defaults(CHECK);
    card.applyDefaults();
    assert.equal(card.read('dev/kmsg'), 'OSI_IMPORT REFUSED internal_error\n');
  });
  withCard('ready', {}, (card) => {
    checkCopy(card, 'OSI_IMPORT CHECK_COPY OK\n', 0);
    card.bin('mv', '#!/bin/sh\nexit 1\n');
    card.defaults(CHECK);
    card.applyDefaults();
    assert.equal(card.read('dev/kmsg'), 'OSI_IMPORT REFUSED internal_error\n');
    assert.equal(card.state(), 'ready');
  });
});

test('check: in every other state it asks nothing and writes nothing', () => {
  for (const state of STATES.filter((s) => s !== 'ready')) withCard(state, {}, (card) => {
    checkCopy(card, 'OSI_IMPORT CHECK_COPY OK\n', 0);
    card.defaults(CHECK);
    card.applyDefaults();
    assert.deepEqual([card.read('calls'), card.read('dev/kmsg'), card.state()], ['', '', state]);
    assert.equal(card.has(`etc/uci-defaults/${CHECK}`), state === 'invalid');
  });
});

// ------------------------------------------------- the other first-boot files

test('94: the import hold defers identityd without a start or a wait', () => {
  for (const state of ['ready', 'checked', 'started', 'held', 'confirmed']) withCard(state, {}, (card) => {
    card.defaults('94_osi_identityd_enable');
    card.write('etc/init.d/osi-identityd', '#!/bin/sh\necho "$1" >>"$OSI_TEST_ROOT/calls"\n', 0o755);
    card.applyDefaults();
    const confirmed = state === 'confirmed';
    assert.deepEqual(card.lines('calls'), confirmed ? ['enable', 'start', 'ready'] : [], state);
    assert.equal(card.has('etc/uci-defaults/94_osi_identityd_enable'), !confirmed);
  });
});

test('95: an imported card enables osi-bootstrap and is never recorded as blank, not even without its files', () => {
  const run = (card) => {
    card.write('etc/uci-defaults/95_osi_bootstrap_enable', fs.readFileSync(path.join(OVERLAY, 'etc/uci-defaults/95_osi_bootstrap_enable'), 'utf8'));
    card.write('etc/init.d/osi-bootstrap', '#!/bin/sh\necho "$1" >>"$OSI_TEST_ROOT/calls"\n', 0o755);
    card.applyDefaults({ OSI_BOOTSTRAP_ROOT: card.root });
    assert.deepEqual(card.lines('calls'), ['enable']);
    return card.has('etc/osi-bootstrap.fresh-install');
  };
  for (const state of STATES.filter((s) => s !== 'none')) withCard(state, {}, (card) => assert.equal(run(card), false, state));
  withCard('none', {}, (card) => {
    card.write('proc/cmdline', 'quiet osi.import=1\n');
    assert.equal(card.state(), 'invalid');
    assert.equal(run(card), false, 'only the boot word is left');
  });
  withCard('none', {}, (card) => assert.equal(run(card), true, 'a blank card is still recorded'));
});

test('96: an imported card gets the version and the absent-only defaults, and keeps everything else', () => {
  for (const state of ['ready', 'checked', 'started', 'held', 'confirmed']) withCard(state, {}, (card) => {
    card.write('usr/libexec/osi-gateway-identity.sh', 'gateway_identity_resolve() { echo resolve >>"$OSI_TEST_ROOT/calls"; }\ngateway_identity_persist() { echo persist >>"$OSI_TEST_ROOT/calls"; }\n');
    card.defaults('96_osi_server_config');
    const before = card.values();
    card.applyDefaults();
    assert.equal(card.read('calls'), '', 'the identity is not touched');
    assert.deepEqual(card.values(), {
      ...before,
      'osi-server.cloud.firmware_version': '1.0.0',
      'osi-server.cloud.journal_photo_cache_bytes': '4294967296',
      'osi-server.cloud.journal_min_free_bytes': '4294967296',
      'osi-server.cloud.journal_media_root': '/data/journal-media'.replace(/^/, card.root),
    });
  });
  withCard('held', {}, (card) => {
    card.defaults('96_osi_server_config');
    card.fail('commit osi-server');
    card.applyDefaults();
    assert.equal(card.has('etc/uci-defaults/96_osi_server_config'), true, 'a failed write is tried again');
  });
  withCard('none', {}, (card) => {
    card.defaults('96_osi_server_config');
    card.applyDefaults();
    assert.equal(card.values()['osi-server.cloud.server_host'], '', 'a new card still gets the whole batch');
  });
});

test('99: hostname and SX1301 gateway_id are left alone on an imported card', () => {
  for (const state of STATES.filter((s) => s !== 'none')) withCard(state, {}, (card) => {
    card.defaults('99_set_hostname', '99_set_sx1301_gateway_id');
    const before = card.values();
    card.applyDefaults();
    assert.deepEqual(card.values(), before, state);
    assert.deepEqual(fs.readdirSync(card.file('etc/uci-defaults')), []);
  });
});

// ------------------------------------------------------ the settings file

const AP = '99_config_chirpstack_ap';
const applySettings = (card, settings) => {
  if (settings !== null) card.write('data/osi-import/settings', Array.isArray(settings) ? `${settings.join('\n')}\n` : settings, 0o600);
  card.defaults(AP);
  const run = card.applyDefaults();
  return { applied: !card.has(`etc/uci-defaults/${AP}`), writes: card.uciWrites().filter((w) => w !== 'commit '), stderr: run.stderr };
};

test('settings: wired and system values alone need no radio and create no access point', () => {
  withCard('checked', {}, (card) => {
    card.setValues(Object.fromEntries(Object.entries(card.values()).filter(([k]) => !k.startsWith('wireless.'))));
    const { applied, stderr } = applySettings(card, SETTINGS_MIN);
    assert.equal(applied, true, stderr);
    const v = card.values();
    assert.equal(v['system.@system[0].hostname'], 'chirpstack-00aabb');
    assert.equal(v['system.@system[0].timezone'], 'CET-1CEST,M3.5.0,M10.5.0/3');
    assert.equal(v['network.lan.proto'], 'dhcp');
    for (const gone of ['system.@system[0].zonename', 'network.lan.ipaddr', 'network.lan.netmask', 'network.wwan', 'dhcp.wwan', 'firewall.@zone[0].masq']) assert.equal(gone in v, false, gone);
    assert.equal(card.read('calls'), '', 'wifi config is not asked');
  });
});

test('settings: a zone name of an old card gets the underscore that OpenWrt 25.12 uses', () => {
  withCard('checked', {}, (card) => {
    const { applied, stderr } = applySettings(card, [...SETTINGS_MIN, 'system.zonename=America/North_Dakota/New Salem']);
    assert.equal(applied, true, stderr);
    assert.equal(card.values()['system.@system[0].zonename'], 'America/North_Dakota/New_Salem');
  });
});

test('settings: an access point, with a name and a password taken literally', () => {
  withCard('checked', {}, (card) => {
    const { applied, stderr } = applySettings(card, SETTINGS_AP);
    assert.equal(applied, true, stderr + card.read('log'));
    const want = {
      'system.@system[0].zonename': 'Europe/Zurich',
      'network.lan.proto': 'static', 'network.lan.ipaddr': '192.168.10.2', 'network.lan.netmask': '255.255.254.0',
      'network.lan.gateway': '192.168.10.1', 'network.lan.dns': '192.168.10.1 192.168.10.3', 'dhcp.lan.ignore': '1',
      'network.wwan': 'interface', 'network.wwan.proto': 'static', 'network.wwan.ipaddr': '192.168.0.1', 'network.wwan.netmask': '255.255.255.0',
      'dhcp.wwan': 'dhcp', 'dhcp.wwan.interface': 'wwan', 'dhcp.wwan.start': '10', 'dhcp.wwan.limit': '50', 'dhcp.wwan.leasetime': '2h',
      'firewall.@zone[0].network': 'lan wwan', 'firewall.@zone[0].masq': '1', 'firewall.@zone[1].network': 'wan wan6',
      'wireless.default_radio0.mode': 'ap', 'wireless.default_radio0.network': 'wwan', 'wireless.default_radio0.encryption': 'psk2',
      'wireless.default_radio0.ssid': ' Hof #1 = "ä" ', 'wireless.default_radio0.key': "a=b 'c' $d #e \\", 'wireless.radio0.country': 'CH', 'wireless.radio0.band': '2g',
    };
    const v = card.values();
    for (const [key, value] of Object.entries(want)) assert.equal(v[key], value, key);
    for (const off of ['wireless.radio0.disabled', 'wireless.default_radio0.disabled']) assert.equal(off in v, false, off);
    assert.equal(card.uciWrites().filter((w) => w.startsWith('set wireless')).pop(), 'set wireless.default_radio0.ssid');
    assert.doesNotMatch(card.read('log'), /Hof|a=b|192\.168/);
  });
});

test('settings: a Wi-Fi client joins the zone named lan, wherever that zone stands', () => {
  const swapped = {};
  for (const [key, value] of Object.entries(STOCK_UCI)) {
    if (key.startsWith('firewall.@zone[')) swapped[key.replace(/\[(\d)\]/, (_, n) => `[${1 - n}]`)] = value;
  }
  for (const [label, uci, at] of [['stock', {}, 0], ['zone 0 is wan', swapped, 1]]) withCard('checked', uci, (card) => {
    if (at) { const v = card.values(); delete v['firewall.@zone[1].masq']; card.setValues(v); }
    const { applied } = applySettings(card, SETTINGS_CLIENT);
    assert.equal(applied, true, card.read('log'));
    const v = card.values();
    assert.equal(v[`firewall.@zone[${at}].name`], 'lan', label);
    assert.equal(v[`firewall.@zone[${at}].network`], 'lan wwan', label);
    assert.equal(v[`firewall.@zone[${1 - at}].network`], 'wan wan6', label);
    assert.equal(v['wireless.default_radio0.mode'], 'sta');
    assert.equal(v['network.wwan.proto'], 'dhcp');
    for (const off of ['wireless.radio0.disabled', 'wireless.default_radio0.disabled']) assert.equal(off in v, false, off);
    assert.equal(v['wireless.radio0.band'], '5g', 'the client keeps the radio values of the image');
    assert.equal('dhcp.wwan' in v, false);
  });
});

test('settings: any other firewall refuses Wi-Fi before the first change, and does not matter without Wi-Fi', () => {
  const zones = {
    'zone 0 has another name and there is no lan': { 'firewall.@zone[0].name': 'farm' },
    'two zones lan': { 'firewall.@zone[1].name': 'lan' },
    'input rejects': { 'firewall.@zone[0].input': 'REJECT' },
    'forward rejects': { 'firewall.@zone[0].forward': 'REJECT' },
    'output rejects': { 'firewall.@zone[0].output': 'REJECT' },
    'wwan already in wan': { 'firewall.@zone[1].network': 'wan wan6 wwan' },
  };
  for (const [label, uci] of Object.entries(zones)) {
    for (const settings of [SETTINGS_CLIENT, SETTINGS_AP]) withCard('checked', uci, (card) => {
      const { applied, writes } = applySettings(card, settings);
      assert.deepEqual([applied, writes], [false, []], label);
    });
    withCard('checked', uci, (card) => assert.equal(applySettings(card, SETTINGS_MIN).applied, true, label));
  }
});

test('settings: a file that breaks a rule is refused whole, and no log names a value', () => {
  const without = (lines, ...keys) => lines.filter((l) => !keys.includes(l.split('=')[0]));
  const change = (lines, key, value) => lines.map((l) => (l.startsWith(`${key}=`) ? `${key}=${value}` : l));
  const cases = {
    'no file': null,
    empty: '',
    'no line end': SETTINGS_MIN.join('\n'),
    'too large': [...SETTINGS_MIN, `system.zonename=${'x'.repeat(4096)}`],
    'NUL byte': `${SETTINGS_MIN.join('\n')}\0\n`,
    'CR line ends': `${SETTINGS_MIN.join('\r\n')}\r\n`,
    tab: [...SETTINGS_MIN, 'system.zonename=a\tb'],
    DEL: [...SETTINGS_MIN, 'system.zonename=a\x7fb'],
    'blank line': [...SETTINGS_MIN, ''],
    comment: ['# comment', ...SETTINGS_MIN],
    'no equals sign': [...SETTINGS_MIN, 'secretword'],
    'empty value': [...SETTINGS_MIN, 'system.zonename='],
    'unknown key': [...SETTINGS_MIN, 'secretword=1'],
    'key with a space': [' system.zonename=UTC', ...SETTINGS_MIN],
    'duplicate key': [...SETTINGS_MIN, 'lan.proto=dhcp'],
    'missing hostname': without(SETTINGS_MIN, 'system.hostname'),
    'missing lan.proto': without(SETTINGS_MIN, 'lan.proto'),
    'address with dhcp': [...SETTINGS_MIN, 'lan.address=192.168.1.2'],
    'static without prefix': without(SETTINGS_AP, 'lan.prefix'),
    'range without a server': [...SETTINGS_AP, 'lan.dhcp_start=5'],
    'server without a range': without(SETTINGS_AP, 'wifi.dhcp_limit'),
    'Wi-Fi without a role': without(SETTINGS_AP, 'wifi.role'),
    'Wi-Fi without a key': without(SETTINGS_AP, 'wifi.key'),
    'open Wi-Fi with a key': change(SETTINGS_AP, 'wifi.encryption', 'none'),
    'access point by dhcp': without(change(SETTINGS_AP, 'wifi.proto', 'dhcp'), 'wifi.address', 'wifi.prefix'),
    'access point with a gateway': [...SETTINGS_AP, 'wifi.gateway=192.168.0.2'],
    'client with a DHCP server': [...SETTINGS_CLIENT, 'wifi.dhcp_server=off'],
  };
  for (const [key, values] of Object.entries({
    'system.hostname': ['-a', 'a b', 'x'.repeat(64), '$(id)'],
    'system.timezone': ['UTC;id', 'a b'],
    'lan.address': ['1.2.3', '1.2.3.4.5', '1.2.3.256', '01.2.3.4', '1..3.4', 'a.b.c.d', '1.2.3.4 '],
    'lan.prefix': ['0', '31', '024', '-1', '4x'],
    'lan.dns': ['1.1.1.1  1.1.1.2', '1.1.1.1 ', '1.1.1.1 1.1.1.2 1.1.1.3 1.1.1.4', '*'],
    'lan.dhcp_server': ['yes'],
    'wifi.role': ['mesh'],
    'wifi.ssid': ['x'.repeat(33), 'ä'.repeat(17)],
    'wifi.encryption': ['wep', 'none+ccmp', 'psk2+', 'psk2+gcmp', 'psk2+ccmp+tkip'],
    'wifi.key': ['short77', 'x'.repeat(64), 'a'.repeat(65), 'pässword'],
    'wifi.country': ['ch', 'CHE', '01'],
    'wifi.dhcp_start': ['0', '65536', '999999999999999999999'],
    'wifi.dhcp_leasetime': ['12x', 'h', '1h2h'],
  })) for (const value of values) cases[`${key}=${value}`] = change(SETTINGS_AP, key, value);
  for (const [label, settings] of Object.entries(cases)) withCard('checked', {}, (card) => {
    if (settings === null) fs.rmSync(card.file('data/osi-import/settings'));
    const { applied, writes } = applySettings(card, settings);
    assert.deepEqual([applied, writes], [false, []], label);
    assert.equal(card.lines('log').length, 1, label);
    assert.match(card.read('log'), /^osi-ap-defaults import settings refused: /);
    assert.doesNotMatch(card.read('log'), /secretword|chirpstack-00|192\.|a=b|Hof/, label);
  });
  withCard('checked', {}, (card) => {
    fs.renameSync(card.file('data/osi-import/settings'), card.file('elsewhere'));
    fs.symlinkSync(card.file('elsewhere'), card.file('data/osi-import/settings'));
    assert.equal(applySettings(card, null).applied, false, 'a link');
  });
});

test('settings: accepted edges', () => {
  const change = (lines, key, value) => lines.map((l) => (l.startsWith(`${key}=`) ? `${key}=${value}` : l));
  for (const [key, value] of [['wifi.key', 'A'.repeat(63)], ['wifi.key', 'aB'.repeat(32)], ['wifi.key', '======== '], ['wifi.ssid', 'ä'.repeat(16)], ['wifi.ssid', '='],
    ['wifi.country', '00'], ['wifi.encryption', 'psk-mixed+tkip+ccmp'], ['wifi.dhcp_leasetime', 'infinite'], ['wifi.dhcp_leasetime', '3600']]) {
    withCard('checked', {}, (card) => {
      const { applied } = applySettings(card, change(SETTINGS_AP, key, value));
      assert.equal(applied, true, `${key}=${value}: ${card.read('log')}`);
    });
  }
  // The file order does not matter.
  withCard('checked', {}, (card) => assert.equal(applySettings(card, [...SETTINGS_AP].reverse()).applied, true));
});

test('settings: a uci failure or a late radio keeps the file, names the option only, and the next boot finishes', () => {
  for (const call of ['set wireless.default_radio0.key', 'set system.@system[0].hostname', 'commit network', 'add_list firewall.@zone[0].network', 'commit wireless']) {
    withCard('checked', {}, (card) => {
      card.fail(call);
      assert.equal(applySettings(card, SETTINGS_AP).applied, false, call);
      assert.doesNotMatch(card.read('log'), /a=b|Hof|chirpstack-00/);
      card.fail();
      card.applyDefaults();
      assert.equal(card.has(`etc/uci-defaults/${AP}`), false, call);
      assert.equal(card.values()['firewall.@zone[0].network'], 'lan wwan');
      assert.equal(card.values()['network.lan.dns'], '192.168.10.1 192.168.10.3');
    });
  }
  withCard('checked', {}, (card) => {
    const values = card.values();
    delete values['wireless.radio0'];
    card.setValues(values);
    assert.equal(applySettings(card, SETTINGS_AP).applied, false);
    assert.equal(card.values()['system.@system[0].timezone'], 'CET-1CEST,M3.5.0,M10.5.0/3', 'the wired part is in place');
    assert.equal('network.wwan' in card.values(), false);
  });
});

test('settings: they are applied in "checked" only', () => {
  for (const [state, kept] of [['ready', true], ['started', true], ['invalid', true], ['held', false], ['confirmed', false]]) withCard(state, {}, (card) => {
    const { applied, writes } = applySettings(card, SETTINGS_AP);
    assert.deepEqual([applied, writes], [!kept, []], state);
  });
});

test('access point on a new card: a failed set logs the option name, not the password', () => {
  withCard('none', {}, (card) => {
    card.defaults(AP);
    card.fail('set wireless.default_radio0.key');
    card.applyDefaults();
    assert.match(card.read('log'), /uci set wireless\.default_radio0\.key failed/);
    assert.doesNotMatch(card.read('log'), /opensmartirrigation/);
  });
});

// ---------------------------------------------------------------- stage A

// The services as stage A sees them. Each writes down its call, whether it
// carried the stage A word, and the state of the card at that moment.
const SERVICE = (name) => `#!/bin/sh
. "$OSI_TEST_ROOT/${LIB}"
echo "${name} $1 flag=\${OSI_IMPORT_STAGE_A:-} state=$(osi_import_state)" >>"$OSI_TEST_ROOT/calls"
[ ! -f "$OSI_TEST_ROOT/cut-${name}-$1" ] || kill -9 "$PPID"
case "$1" in
start) : >"$OSI_TEST_ROOT/running-${name}" ;;
stop) [ -f "$OSI_TEST_ROOT/stuck-${name}" ] || rm -f "$OSI_TEST_ROOT/running-${name}" ;;
esac
`;

// ChirpStack under procd. The clock is ROOT/proc/uptime and moves only when a
// script sleeps, so an hour passes in seconds. ROOT/plan has one "SECONDS EVENT"
// per line, counted from the start of ChirpStack: exit, restart (another PID),
// reuse (a restart that gets the same PID) or api (it answers from then on).
const PROCD = `now() { read -r up rest <"$OSI_TEST_ROOT/proc/uptime"; now="\${up%.*}"; }
spawn() { # PID
	now
	mkdir -p "$OSI_TEST_ROOT/proc/$1"
	echo "$1 (chirp) stack) S 1 1 1 0 -1 4194560 9 9 9 9 9 9 9 9 20 0 12 0 \${now}00 99 99" >"$OSI_TEST_ROOT/proc/$1/stat"
	echo "$1" >"$OSI_TEST_ROOT/running-chirpstack"
}
gone() {
	rm -rf "$OSI_TEST_ROOT"/proc/[0-9]*
	rm -f "$OSI_TEST_ROOT/running-chirpstack"
}
events() {
	[ -f "$OSI_TEST_ROOT/plan" ] && [ -f "$OSI_TEST_ROOT/started-at" ] || return 0
	now
	since=$((now - $(cat "$OSI_TEST_ROOT/started-at")))
	while read -r at event; do
		[ "$since" -ge "$at" ] || { echo "$at $event"; continue; }
		echo "$since" >"$OSI_TEST_ROOT/did-$event"
		case "$event" in
		exit) gone ;;
		restart) gone; spawn 4243 ;;
		reuse) gone; spawn 4242 ;;
		esac
	done <"$OSI_TEST_ROOT/plan" >"$OSI_TEST_ROOT/plan.next"
	mv "$OSI_TEST_ROOT/plan.next" "$OSI_TEST_ROOT/plan"
}
`;

const stageCard = (state = 'checked', uci = {}) => {
  const card = new Card(state, uci);
  card.write('etc/init.d/osi-bootstrap', fs.readFileSync(path.join(OVERLAY, 'etc/init.d/osi-bootstrap'), 'utf8'), 0o755);
  for (const name of ['chirpstack-concentratord', 'chirpstack']) card.write(`etc/init.d/${name}`, SERVICE(name), 0o755);
  card.write('etc/init.d/osi-edge', `${SERVICE('osi-edge')}cat "$OSI_TEST_ROOT/key-out" 2>/dev/null\nexit "$(cat "$OSI_TEST_ROOT/key-rc" 2>/dev/null || echo 0)"\n`, 0o755);
  card.write('proc/uptime', '100.00 350.00\n');
  card.write('procd', PROCD);
  card.write('etc/init.d/chirpstack', `${SERVICE('chirpstack')}. "$OSI_TEST_ROOT/procd"
case "$1" in
start)
	rm -f "$OSI_TEST_ROOT/running-chirpstack"
	now
	echo "$now" >"$OSI_TEST_ROOT/started-at"
	spawn 4242
	events ;;
stop) [ -f "$OSI_TEST_ROOT/stuck-chirpstack" ] || gone ;;
esac
`, 0o755);
  // Each sleep moves the clock by OSI_TEST_STEP times its own length.
  card.bin('sleep', `#!/bin/sh
. "$OSI_TEST_ROOT/procd"
now
echo "$((now + $1 * \${OSI_TEST_STEP:-1})).00 1.00" >"$OSI_TEST_ROOT/proc/uptime"
events
[ -n "\${OSI_TEST_STEP:-}" ] || exec /bin/sleep 0.05
`);
  card.bin('ubus', `#!/bin/sh
[ "$*" = 'call service list {"name":"chirpstack"}' ] || exit 2
pid="$(cat "$OSI_TEST_ROOT/running-chirpstack" 2>/dev/null)"
echo "{\\"chirpstack\\":{\\"instances\\":{\\"instance1\\":{\\"running\\":\${pid:+true}\${pid:-false}\${pid:+,\\"pid\\":$pid}}}}}" | sed 's/true[0-9]*/true/'
`);
  card.write('radio', `${EUI.toLowerCase()}\n`);
  card.write('usr/bin/gateway-id.sh', '[ -f "$OSI_TEST_ROOT/running-chirpstack-concentratord" ] && cat "$OSI_TEST_ROOT/radio" || echo "Could not read Gateway ID"\n');
  card.bin('pgrep', `#!/bin/sh
case "$1 $2" in
'-f /usr/bin/chirpstack-concentratord-') [ -f "$OSI_TEST_ROOT/running-chirpstack-concentratord" ] ;;
'-f ^/usr/bin/chirpstack ') [ -f "$OSI_TEST_ROOT/running-chirpstack" ] ;;
*) exit 2 ;;
esac
`);
  card.bin('curl', '#!/bin/sh\necho "<html>"\n[ -f "$OSI_TEST_ROOT/running-chirpstack" ] && { [ ! -f "$OSI_TEST_ROOT/slow-api" ] || [ -f "$OSI_TEST_ROOT/did-api" ]; }\n');
  card.bin('jsonfilter', `#!${process.execPath}
const read = require('node:fs').readFileSync;
if (process.argv[2] === '-e') {
  if (process.argv[3] !== '@.chirpstack.instances[*].pid') process.exit(2);
  for (const { pid } of Object.values(JSON.parse(read(0, 'utf8')).chirpstack.instances)) if (pid) console.log(pid);
  process.exit(0);
}
const [, , , file, , expr] = process.argv;
const value = expr.slice(2).split('.').reduce((o, k) => (o || {})[k], JSON.parse(require('node:fs').readFileSync(file, 'utf8')));
if (value === undefined) process.exit(1);
console.log(value);
`);
  return card;
};
const BOOT = '. ./etc/init.d/osi-bootstrap; boot';
const bootEnv = (card, env = {}) => ({ OSI_BOOTSTRAP_ROOT: card.root, OSI_BOOTSTRAP_TRIES: '2', OSI_BOOTSTRAP_WAIT: '1', ...env });
const bootstrap = (card, env = {}) => {
  card.write('log', '');
  card.write('calls', '');
  return card.sh(BOOT, bootEnv(card, env));
};
const importLines = (card) => card.lines('log').filter((l) => l.includes('OSI_IMPORT'));
const WAIT_LINE = 'osi-bootstrap waiting for ChirpStack to migrate its database, for up to 60 minutes';
const bothHolds = (card) => card.has('etc/osi-import.hold') && card.has('data/db/farming.db.osi-recovery');
const running = (card) => fs.readdirSync(card.root).filter((f) => f.startsWith('running-'));

test('stage A on an SX1302: measures the radio, migrates, changes the key and ends held', () => {
  const card = stageCard();
  try {
    const run = bootstrap(card);
    assert.equal(run.status, 0, run.stderr);
    assert.deepEqual(card.lines('log'), [WAIT_LINE, 'osi-bootstrap OSI_IMPORT STAGE_A OK']);
    assert.deepEqual(card.lines('calls'), [
      'chirpstack-concentratord start flag=1 state=started',
      'chirpstack-concentratord stop flag= state=started',
      'chirpstack start flag=1 state=started',
      'osi-edge provision_import flag=1 state=started',
    ]);
    assert.equal(card.state(), 'held');
    assert.deepEqual(running(card), ['running-chirpstack'], 'the radio is off again');
    assert.deepEqual(fs.readdirSync(card.file('data/osi-import')), ['manifest.started']);
    assert.equal(card.has('etc/osi-import.hold'), true);
    // The second boot repeats nothing.
    bootstrap(card);
    assert.deepEqual([card.read('log'), card.read('calls'), card.state()], ['', '', 'held']);
  } finally { card.cleanup(); }
});

const SX1301 = { 'chirpstack-concentratord.@global[0].chipset': 'SX1301', 'chirpstack-concentratord.@sx1301[0].gateway_id': EUI.toLowerCase() };
test('stage A: a stalled radio lookup and its child stop, partial output cannot pass', () => {
  const card = stageCard();
  try {
    card.bin('sleep', '#!/bin/sh\nexec /bin/sleep "$@"\n');
    card.write('usr/bin/gateway-id.sh', `
echo $$ >>"$OSI_TEST_ROOT/lookup-pids"
cat "$OSI_TEST_ROOT/radio"
/bin/sleep 12 &
echo $! >>"$OSI_TEST_ROOT/lookup-pids"
wait
`);
    const start = performance.now();
    const result = bootstrap(card);
    const elapsed = performance.now() - start;
    assert.equal(result.status, 0, result.stderr);
    assert.deepEqual(importLines(card), ['osi-bootstrap OSI_IMPORT REFUSED eui_mismatch']);
    assert.ok(elapsed < 11000, `two 3 s limits and one retry delay took ${elapsed} ms`);
    assert.deepEqual([card.state(), bothHolds(card), running(card)], ['started', true, []]);
    assert.deepEqual(card.lines('calls'), [
      'chirpstack-concentratord start flag=1 state=started',
      'chirpstack-concentratord stop flag= state=started',
    ]);
    const pids = card.lines('lookup-pids');
    assert.equal(pids.length, 4);
    for (const pid of pids) assert.throws(() => process.kill(Number(pid), 0), { code: 'ESRCH' });
  } finally { card.cleanup(); }
});

test('stage A on an SX1301: compares the saved values and never starts the radio', () => {
  for (const confidence of ['', 'authoritative', 'persisted']) {
    const card = stageCard('checked', { ...SX1301, 'osi-server.cloud.device_eui_confidence': confidence });
    try {
      bootstrap(card);
      assert.deepEqual(importLines(card), ['osi-bootstrap OSI_IMPORT STAGE_A OK']);
      assert.doesNotMatch(card.read('calls'), /concentratord/);
    } finally { card.cleanup(); }
  }
});

const manifest = (change) => (card) => card.write('data/osi-import/manifest.checked', JSON.stringify({ gatewayEui: EUI, boardFact: { macSuffix: '00AABB' }, ...change }));
const setUci = (values) => (card) => card.setValues({ ...card.values(), ...values });
const key = (out, rc) => (card) => { card.write('key-out', out); card.write('key-rc', String(rc)); };
const BOOT_CODES = ['ids_missing', 'tenant_mismatch', 'loracloud_unacknowledged', 'eui_mismatch', 'hold_state_invalid', 'stage_a_interrupted',
  'board_mismatch', 'api_secret_missing', 'migration_failed', 'key_change_failed', 'internal_error'];

// Before the rename the card is not spent.
test('stage A: a refusal before the rename leaves the card "checked" and starts nothing', () => {
  for (const [label, code, prepare] of [
    ['settings not applied', 'internal_error', (c) => c.write(`etc/uci-defaults/${AP}`, '')],
    ['no EUI in the manifest', 'internal_error', manifest({ gatewayEui: undefined })],
    ['odd EUI in the manifest', 'internal_error', manifest({ gatewayEui: 'x' })],
    ['no board fact', 'internal_error', manifest({ boardFact: undefined })],
    ['another board', 'board_mismatch', (c) => c.write('sys/class/net/eth0/address', '02:00:00:00:aa:bc\n')],
    ['no eth0', 'board_mismatch', (c) => fs.rmSync(c.file('sys/class/net/eth0/address'))],
    ['a rename that fails', 'internal_error', (c) => c.bin('mv', '#!/bin/sh\nexit 1\n')],
  ]) {
    const card = stageCard();
    try {
      prepare(card);
      bootstrap(card);
      assert.deepEqual(card.lines('log'), [`osi-bootstrap OSI_IMPORT REFUSED ${code}`], label);
      assert.deepEqual([card.state(), card.read('calls')], ['checked', ''], label);
      assert.equal(card.has('data/osi-import/settings'), true, label);
    } finally { card.cleanup(); }
  }
});

test('stage A: a refusal after the rename stops its services, keeps both holds, and the next boot starts nothing', () => {
  const cases = [
    ['another radio', 'eui_mismatch', (c) => c.write('radio', `${OTHER_EUI}\n`)],
    ['no answer from the radio', 'eui_mismatch', (c) => c.write('radio', 'Could not read Gateway ID\n')],
    ['two radios', 'eui_mismatch', (c) => c.write('radio', `${EUI} / ${EUI} (slot1)\n`)],
    ['a radio service that does not stop', 'internal_error', (c) => c.write('stuck-chirpstack-concentratord', '')],
    ['another chip', 'eui_mismatch', setUci({ 'chirpstack-concentratord.@global[0].chipset': '2g4' })],
    ['SX1301 without gateway_id', 'eui_mismatch', setUci({ ...SX1301, 'chirpstack-concentratord.@sx1301[0].gateway_id': '' })],
    ['SX1301 with another saved EUI', 'eui_mismatch', setUci({ ...SX1301, 'osi-server.cloud.device_eui': OTHER_EUI })],
    ['SX1301 with a provisional EUI', 'eui_mismatch', setUci({ ...SX1301, 'osi-server.cloud.device_eui_confidence': 'provisional' })],
    ['no API secret', 'api_secret_missing', setUci({ 'chirpstack.@api[0].secret': '' })],
    ['the secret script is still there', 'api_secret_missing', (c) => c.write('etc/uci-defaults/90_set_random_api_key', '')],
    ...BOOT_CODES.map((code) => [`provision_import says ${code}`, code, key(`OSI_IMPORT REFUSED ${code}\n`, 1)]),
    ['provision_import says nothing', 'internal_error', key('', 1)],
    ['provision_import says two lines', 'internal_error', key('OSI_IMPORT REFUSED ids_missing\nOSI_IMPORT REFUSED ids_missing\n', 1)],
    ['provision_import uses a check code', 'internal_error', key('OSI_IMPORT REFUSED water_pending\n', 1)],
    ['provision_import refuses with 0', 'internal_error', key('OSI_IMPORT REFUSED ids_missing\n', 0)],
    ['provision_import is a wrong call', 'internal_error', key('OSI_IMPORT REFUSED ids_missing\n', 2)],
    ['the env file is incomplete at the end', 'internal_error', (c) => c.write('srv/node-red/.chirpstack.env', `${ENV_LINES.slice(0, -1).join('\n')}\n`)],
  ];
  for (const [label, code, prepare] of cases) {
    const card = stageCard();
    try {
      prepare(card);
      bootstrap(card);
      assert.deepEqual(card.lines('log').filter((l) => l !== WAIT_LINE), [`osi-bootstrap OSI_IMPORT REFUSED ${code}`], label);
      assert.equal(card.state(), 'started', label);
      assert.equal(bothHolds(card), true, label);
      if (!label.includes('does not stop')) assert.deepEqual(running(card), [], label);
      bootstrap(card);
      assert.deepEqual(card.lines('log'), ['osi-bootstrap OSI_IMPORT REFUSED stage_a_interrupted'], label);
      assert.equal(card.read('calls'), '', label);
    } finally { card.cleanup(); }
  }
});

test('stage A: a power cut at each service call ends in "started", and no second key is ever asked for', () => {
  for (const cut of ['chirpstack-concentratord-start', 'chirpstack-concentratord-stop', 'chirpstack-start', 'osi-edge-provision_import']) {
    const card = stageCard();
    try {
      card.write(`cut-${cut}`, '');
      const run = bootstrap(card);
      // provision_import runs in a command substitution, whose own shell dies.
      if (cut !== 'osi-edge-provision_import') assert.equal(run.signal, 'SIGKILL', cut);
      fs.rmSync(card.file(`cut-${cut}`));
      assert.equal(card.state(), 'started', cut);
      assert.equal(bothHolds(card), true, cut);
      bootstrap(card);
      assert.deepEqual(card.lines('log'), ['osi-bootstrap OSI_IMPORT REFUSED stage_a_interrupted'], cut);
      assert.equal(card.read('calls'), '', cut);
    } finally { card.cleanup(); }
  }
});

// The wait for the migration. An SX1301 card, so that only ChirpStack runs.
const elapsedLine = (minutes) => `osi-bootstrap still waiting for ChirpStack after ${minutes} minutes`;
const migrate = (plan, step, body, prepare = () => {}) => {
  const card = stageCard('checked', SX1301);
  try {
    card.write('slow-api', '');
    card.write('plan', plan.map((l) => `${l}\n`).join(''));
    prepare(card);
    const copy = card.read('data/osi-import/chirpstack-0.9.sqlite');
    const run = bootstrap(card, { OSI_TEST_STEP: String(step) });
    assert.equal(run.status, 0, run.stderr);
    const waited = Number.parseInt(card.read('proc/uptime'), 10) - 100;
    body(card, waited, copy);
  } finally { card.cleanup(); }
};
// What every refusal leaves: no process, both holds, the copy, a spent card.
const refusedMigration = (card, copy, label) => {
  assert.equal(importLines(card).pop(), 'osi-bootstrap OSI_IMPORT REFUSED migration_failed', label);
  assert.equal(importLines(card).length, 1, label);
  assert.deepEqual(running(card), [], label);
  assert.deepEqual(fs.readdirSync(card.file('proc')).filter((f) => /^\d/.test(f)), [], label);
  assert.equal(card.lines('calls').pop(), 'chirpstack stop flag= state=started', label);
  assert.doesNotMatch(card.read('calls'), /osi-edge/, 'no key operation');
  assert.equal(card.lines('calls').filter((l) => l.startsWith('chirpstack start')).length, 1, label);
  assert.deepEqual([card.state(), bothHolds(card)], ['started', true], label);
  assert.equal(card.read('data/osi-import/chirpstack-0.9.sqlite'), copy, label);
  assert.equal(card.has('data/osi-import/settings'), true, label);
  bootstrap(card);
  assert.deepEqual([card.lines('log'), card.read('calls')], [['osi-bootstrap OSI_IMPORT REFUSED stage_a_interrupted'], ''], label);
};

test('stage A: ChirpStack that answers after ten minutes is waited for', () => {
  migrate(['605 api'], 10, (card, waited) => {
    assert.ok(waited >= 605 && waited <= 630, `${waited} s`);
    assert.deepEqual(card.lines('log'), [WAIT_LINE, elapsedLine(5), elapsedLine(10), 'osi-bootstrap OSI_IMPORT STAGE_A OK']);
    assert.equal(card.state(), 'held');
    assert.deepEqual(running(card), ['running-chirpstack']);
  });
});

test('stage A: ChirpStack that exits or is restarted is refused at once', () => {
  for (const event of ['exit', 'restart', 'reuse']) migrate([`400 ${event}`, '402 api'], 1, (card, waited, copy) => {
    assert.ok(waited >= 400 && waited <= 402, `${event}: ${waited} s`);
    assert.deepEqual(card.lines('log').slice(0, 2), [WAIT_LINE, elapsedLine(5)], event);
    refusedMigration(card, copy, event);
  });
});

test('stage A: ChirpStack that is gone or already restarted at the first look is refused', () => {
  migrate(['0 exit'], 1, (card, waited, copy) => refusedMigration(card, copy, 'exit'));
  // procd restarts five seconds after an exit. The slow ubus call lets that
  // restart happen before the first look.
  for (const event of ['restart', 'reuse']) migrate([`5 ${event}`, '5 api'], 1, (card, waited, copy) => refusedMigration(card, copy, event), (card) => {
    card.write('bin/ubus', card.read('bin/ubus').replace('\n', '\nsleep 6\n'), 0o755);
  });
});

test('stage A: a restart hidden behind the first good answer is refused', () => {
  migrate([], 1, (card, waited, copy) => refusedMigration(card, copy, 'restart'), (card) => {
    card.write('plan', '1 restart\n');
    card.bin('curl', '#!/bin/sh\nsleep 1\nexit 0\n');
  });
});

test('stage A: the first good answer must arrive before the migration deadline', () => {
  for (const seconds of [3599, 3600, 3601]) {
    migrate([], 1, (card, waited, copy) => {
      assert.equal(waited, seconds);
      if (seconds < 3600) assert.equal(card.state(), 'held');
      else refusedMigration(card, copy, 'late answer');
    }, (card) => {
      card.write('bin/ubus', card.read('bin/ubus').replace('\n', '\nsleep 3598\n'), 0o755);
      card.bin('curl', `#!/bin/sh\nsleep ${seconds - 3598}\nexit 0\n`);
    });
  }
});

test('stage A: ChirpStack that never answers is refused after 60 minutes, with a line every 5', () => {
  migrate([], 20, (card, waited, copy) => {
    assert.ok(waited >= 3600 && waited <= 3640, `${waited} s`);
    assert.deepEqual(card.lines('log').slice(0, -1), [WAIT_LINE, ...[5, 10, 15, 20, 25, 30, 35, 40, 45, 50, 55].map(elapsedLine)]);
    refusedMigration(card, copy, 'limit');
  });
});

test('stage A: pgrep errors never prove a service stopped', () => {
  for (const status of [2, 127]) for (const radio of [true, false]) {
    const card = radio ? stageCard() : stageCard('checked', SX1301);
    try {
      card.bin('pgrep', `#!/bin/sh\necho checked >>"$OSI_TEST_ROOT/lookups"\nexit ${status}\n`);
      key('OSI_IMPORT REFUSED key_change_failed\n', 1)(card);
      bootstrap(card, { OSI_TEST_STEP: '1' });
      assert.equal(card.lines('lookups').length, 2);
      const cause = radio ? 'internal_error' : 'key_change_failed';
      assert.deepEqual(importLines(card), [`osi-bootstrap OSI_IMPORT REFUSED ${cause}`]);
      if (radio) assert.doesNotMatch(card.read('calls'), /chirpstack start/);
      else assert.match(card.read('log'), /ChirpStack is still running after its stop/);
      spent(card, `pgrep ${status}`);
    } finally { card.cleanup(); }
  }
});

test('stage A: a process that outlives the stop is reported, and nothing goes on', () => {
  migrate([], 1, (card) => {
    assert.deepEqual(card.lines('log'), [WAIT_LINE, 'osi-bootstrap OSI_IMPORT REFUSED key_change_failed',
      'osi-bootstrap ChirpStack is still running after its stop']);
    assert.deepEqual(card.lines('before-stop'), [WAIT_LINE, 'osi-bootstrap OSI_IMPORT REFUSED key_change_failed']);
    assert.deepEqual(running(card), ['running-chirpstack']);
    assert.deepEqual([card.state(), bothHolds(card)], ['started', true]);
    spent(card, 'ChirpStack survived stop');
  }, (card) => {
    fs.rmSync(card.file('slow-api'));
    const service = 'etc/init.d/chirpstack';
    card.write(service, card.read(service).replace('\n',
      '\n[ "$1" != stop ] || cp "$OSI_TEST_ROOT/log" "$OSI_TEST_ROOT/before-stop"\n'), 0o755);
    card.write('stuck-chirpstack', '');
    key('OSI_IMPORT REFUSED key_change_failed\n', 1)(card);
  });
});

test('stage A: a real process and the real /proc: its exit is seen within seconds', () => {
  const card = stageCard('checked', SX1301);
  try {
    card.write('slow-api', '');
    fs.rmSync(card.file('proc/uptime'));
    fs.symlinkSync('/proc/uptime', card.file('proc/uptime'));
    card.bin('sleep', '#!/bin/sh\nexec /bin/sleep "$@"\n');
    card.write('etc/init.d/chirpstack', `${SERVICE('chirpstack')}[ "$1" = start ] || { rm -f "$OSI_TEST_ROOT/running-chirpstack"; exit 0; }
/bin/sleep 3 >/dev/null 2>&1 &
echo $! >"$OSI_TEST_ROOT/running-chirpstack"
ln -s /proc/$! "$OSI_TEST_ROOT/proc/$!"
`, 0o755);
    const start = performance.now();
    bootstrap(card);
    const elapsed = performance.now() - start;
    assert.deepEqual(card.lines('log'), [WAIT_LINE, 'osi-bootstrap OSI_IMPORT REFUSED migration_failed']);
    assert.ok(elapsed > 2500 && elapsed < 9000, `${elapsed} ms`);
  } finally { card.cleanup(); }
});

// What keeps the water off: no forwarder, radio process or osi-edge may start.
const nothingMayStart = (card, label) => {
  for (const name of Object.keys(ALLOWED)) {
    assert.equal(card.sh(`. ./${LIB}; osi_import_allows ${name}`).status, 1, `${label}: ${name}`);
  }
};
// The next boot of a spent card: one line, no service call, no second key.
const spent = (card, label) => {
  nothingMayStart(card, label);
  bootstrap(card);
  assert.deepEqual([card.lines('log'), card.read('calls')], [['osi-bootstrap OSI_IMPORT REFUSED stage_a_interrupted'], ''], label);
  assert.deepEqual([card.state(), bothHolds(card)], ['started', true], label);
};
// sync fails, or the power goes, at one of its three calls.
const AT = {
  rename: '[ ! -f etc/osi-bootstrap.done ]',
  stamp: '[ -f etc/osi-bootstrap.done ] && [ -f data/db/farming.db.osi-recovery ]',
  removal: '[ ! -f data/db/farming.db.osi-recovery ]',
};
const syncAt = (card, at, action) => card.bin('sync', `#!/bin/sh
cd "$OSI_TEST_ROOT" || exit 1
if ${AT[at]}; then ${action}; fi
exit 0
`);

test('stage A: a failing sync refuses before the recovery hold goes, and is ignored after it', () => {
  for (const at of ['rename', 'stamp']) {
    const card = stageCard();
    try {
      syncAt(card, at, 'exit 1');
      bootstrap(card);
      assert.deepEqual(importLines(card), ['osi-bootstrap OSI_IMPORT REFUSED internal_error'], at);
      assert.deepEqual(running(card), [], at);
      spent(card, at);
    } finally { card.cleanup(); }
  }
  const card = stageCard();
  try {
    syncAt(card, 'removal', 'echo tried >>synced; exit 1');
    bootstrap(card);
    assert.deepEqual(card.lines('synced'), ['tried']);
    assert.deepEqual(importLines(card), ['osi-bootstrap OSI_IMPORT STAGE_A OK']);
    assert.doesNotMatch(card.read('calls'), /^chirpstack stop/m);
    assert.deepEqual([card.state(), running(card)], ['held', ['running-chirpstack']]);
  } finally { card.cleanup(); }
});

test('stage A: a power cut between the stamp and the removal of the recovery hold leaves a spent card; one after it, a held card', () => {
  for (const [at, state] of [['stamp', 'started'], ['removal', 'held']]) {
    const card = stageCard();
    try {
      syncAt(card, at, 'kill -9 "$PPID"');
      assert.equal(bootstrap(card).signal, 'SIGKILL', at);
      assert.equal(card.has('etc/osi-bootstrap.done'), true, at);
      assert.deepEqual([card.state(), card.has('etc/osi-import.hold')], [state, true], at);
      assert.deepEqual(importLines(card), [], at);
      card.bin('sync', '#!/bin/sh\nexit 0\n');
      if (state === 'started') { spent(card, at); continue; }
      bootstrap(card);
      assert.deepEqual([card.read('log'), card.read('calls'), card.state()], ['', '', 'held'], 'nothing is repeated');
    } finally { card.cleanup(); }
  }
});

test('stage A: a recovery hold that cannot be removed is a refusal, and stays a hold', () => {
  const card = stageCard();
  try {
    card.bin('rm', '#!/bin/sh\ncase "$*" in *farming.db.osi-recovery) exit 1 ;; esac\nPATH="${PATH#*:}"\nexec rm "$@"\n');
    bootstrap(card);
    assert.deepEqual(importLines(card), ['osi-bootstrap OSI_IMPORT REFUSED internal_error']);
    assert.equal(card.lines('calls').pop(), 'chirpstack stop flag= state=started');
    assert.deepEqual([running(card), card.has('etc/osi-bootstrap.done')], [[], true]);
    spent(card, 'removal');
  } finally { card.cleanup(); }
});

test('stage A: a provision_import that never returns keeps both holds, before and after the power cut', async () => {
  const card = stageCard();
  let child;
  try {
    card.write('etc/init.d/osi-edge', `${SERVICE('osi-edge')}echo "$$" >"$OSI_TEST_ROOT/hung"\nexec /bin/sleep 60\n`, 0o755);
    card.write('log', '');
    card.write('calls', '');
    child = spawn(SHELL, ['-c', BOOT], { ...card.options(bootEnv(card)), stdio: 'ignore', detached: true });
    const closed = new Promise((resolve) => { child.on('close', resolve); });
    for (let i = 0; i < 200 && !card.read('hung').trim(); i += 1) await new Promise((resolve) => { setTimeout(resolve, 100); });
    const hung = Number(card.read('hung'));
    assert.ok(hung > 0, 'the call was reached');
    await new Promise((resolve) => { setTimeout(resolve, 1000); });
    assert.equal(child.exitCode, null, 'stage A still waits');
    process.kill(hung, 0);
    // The evidence, taken while it hangs.
    const log = card.lines('log');
    const calls = card.lines('calls');
    assert.deepEqual([card.state(), bothHolds(card), card.has('etc/osi-bootstrap.done')], ['started', true, false]);
    assert.equal(card.has('data/osi-import/chirpstack-0.9.sqlite'), true);
    nothingMayStart(card, 'during the hang');
    assert.deepEqual(log, [WAIT_LINE]);
    assert.equal(calls.filter((l) => l.startsWith('osi-edge')).length, 1);
    // The power cut.
    process.kill(-child.pid, 'SIGKILL');
    await closed;
    child = undefined;
    for (let i = 0; i < 50; i += 1) {
      try { process.kill(hung, 0); } catch { break; }
      await new Promise((resolve) => { setTimeout(resolve, 50); });
    }
    assert.throws(() => process.kill(hung, 0), { code: 'ESRCH' });
    spent(card, 'after the cut');
  } finally {
    if (child) { try { process.kill(-child.pid, 'SIGKILL'); } catch { /* already gone */ } }
    card.cleanup();
  }
});

test('a blank card keeps its own wait for ChirpStack', () => {
  const card = stageCard('none');
  try {
    card.write('slow-api', '');
    card.write('etc/osi-bootstrap.fresh-install', '');
    card.write('etc/init.d/osi-identityd', '#!/bin/sh\nexit 0\n', 0o755);
    // The shipped values: 24 tries, 5 seconds apart.
    bootstrap(card, { OSI_TEST_STEP: '1', OSI_BOOTSTRAP_TRIES: '', OSI_BOOTSTRAP_WAIT: '' });
    assert.equal(Number.parseInt(card.read('proc/uptime'), 10), 100 + 24 * 5);
    assert.deepEqual(card.lines('log'), ['osi-bootstrap ChirpStack not ready after 120 seconds; will retry next boot']);
    assert.equal(card.read('calls'), '');
  } finally { card.cleanup(); }
});

test('osi-bootstrap in the other states: no service call, and no provisioning from fresh', () => {
  for (const [state, lines] of [['ready', []], ['started', ['osi-bootstrap OSI_IMPORT REFUSED stage_a_interrupted']], ['held', []], ['confirmed', []],
    ['invalid', [`osi-bootstrap ${HELD_LINE}`]]]) {
    const card = stageCard(state);
    try {
      card.write('etc/osi-bootstrap.fresh-install', '');
      const run = bootstrap(card);
      assert.equal(run.status, 0, run.stderr);
      assert.deepEqual([importLines(card), card.read('calls')], [lines, ''], state);
    } finally { card.cleanup(); }
  }
});

// ------------------------------------------------------------ the osi-edge init

const edge = (card, call, env = {}) => {
  card.install(EDGE_INIT, 'edge');
  card.write('usr/libexec/osi-gateway-identity.sh', `gateway_identity_heal() { echo heal >>"$OSI_TEST_ROOT/calls"; GATEWAY_IDENTITY_DEVICE_EUI=${OTHER_EUI}; GATEWAY_IDENTITY_DEVICE_EUI_CONFIDENCE=authoritative; }
gateway_identity_resolve() { echo resolve >>"$OSI_TEST_ROOT/calls"; }
normalize_gateway_eui() { printf '%s\\n' "$1"; }
`);
  card.write('usr/bin/osi-edge', '#!/bin/sh\necho "run $* eui=$DEVICE_EUI confidence=$DEVICE_EUI_CONFIDENCE root=${OSI_EDGE_DATA_ROOT-unset} stage=${OSI_IMPORT_STAGE_A-unset}" >>"$OSI_TEST_ROOT/calls"\n', 0o755);
  card.write('calls', '');
  card.write('log', '');
  return card.sh(`procd_open_instance() { echo open >>"$OSI_TEST_ROOT/calls"; }
procd_close_instance() { :; }
procd_set_param() { [ "$1" != env ] || printf '%s\\n' "$@" | grep '^DEVICE_EUI' >>"$OSI_TEST_ROOT/calls"; }
. ./edge
${call}`, env);
};

test('osi-edge: starts in none, held and confirmed; a refused start is a failed start', () => {
  for (const state of STATES) withCard(state, {}, (card) => {
    const run = edge(card, 'start_service; service_started');
    const want = ALLOWED.edge.includes(state);
    assert.equal(run.status, want ? 0 : 1, `${state}: ${run.stderr}`);
    assert.equal(card.lines('calls').includes('open'), want, state);
    if (state === 'invalid') assert.deepEqual(importLines(card), [`osi-import ${HELD_LINE}`]);
  });
});

test('osi-edge: an import that is not confirmed reads the saved identity and writes nothing', () => {
  const inherited = { GATEWAY_IDENTITY_DEVICE_EUI: OTHER_EUI, GATEWAY_IDENTITY_DEVICE_EUI_CONFIDENCE: 'provisional' };
  for (const [state, call] of [['held', 'start_service'], ['started', 'provision_import']]) withCard(state, {}, (card) => {
    const before = card.values();
    edge(card, call, state === 'started' ? { ...inherited, OSI_IMPORT_STAGE_A: '1' } : inherited);
    assert.doesNotMatch(card.read('calls'), /heal|resolve/, state);
    assert.match(card.read('calls'), new RegExp(EUI));
    assert.doesNotMatch(card.read('calls'), new RegExp(`${OTHER_EUI}|provisional`));
    assert.deepEqual([card.values(), card.uciWrites()], [before, []]);
  });
  for (const state of ['none', 'confirmed']) withCard(state, {}, (card) => {
    edge(card, 'start_service');
    assert.match(card.read('calls'), /^heal\n/, 'the ordinary path is back');
  });
});

test('osi-edge: provision_import drops a data root from the caller; provision_fresh is for cards without an import', () => {
  withCard('started', {}, (card) => {
    edge(card, 'provision_import', { OSI_IMPORT_STAGE_A: '1', OSI_EDGE_DATA_ROOT: '/somewhere/else' });
    assert.deepEqual(card.lines('calls'), [`run provision import-key-only eui=${EUI} confidence=authoritative root=unset stage=unset`]);
  });
  for (const state of STATES) withCard(state, {}, (card) => {
    const run = edge(card, 'provision_fresh');
    assert.equal(run.status, state === 'none' ? 0 : 1, state);
    assert.equal(/run provision fresh/.test(card.read('calls')), state === 'none', state);
  });
});

test('osi-edge: provision_import requires the stage A flag and "started", before the identity or osi-edge is touched', () => {
  const refused = (card, label, env = {}) => {
    const before = card.values();
    const run = edge(card, 'provision_import', env);
    assert.deepEqual([run.status, run.stdout], [1, `${HELD_LINE}\n`], `${label}: ${run.stderr}`);
    assert.deepEqual([card.read('calls'), importLines(card)], ['', [`osi-edge ${HELD_LINE}`]], label);
    assert.deepEqual([card.values(), card.uciWrites()], [before, []], label);
  };
  for (const state of STATES) withCard(state, {}, (card) => {
    const stage = { OSI_IMPORT_STAGE_A: '1' };
    refused(card, state);
    if (state !== 'started') { refused(card, state, stage); return; }
    refused(card, state, { OSI_IMPORT_STAGE_A: '0' });
    const run = edge(card, 'provision_import', stage);
    assert.deepEqual([run.status, run.stdout, importLines(card)], [0, '', []], run.stderr);
    assert.match(card.read('calls'), /^run provision import-key-only /);
  });
  // An image without the state library, with and without the hold.
  for (const state of ['none', 'started']) withCard(state, {}, (card) => {
    fs.rmSync(card.file(LIB));
    refused(card, `${state}, no library`, { OSI_IMPORT_STAGE_A: '1' });
  });
  // By hand after stage A, and again after the confirmation.
  const card = stageCard();
  try {
    bootstrap(card);
    assert.equal(card.state(), 'held');
    refused(card, 'held after stage A');
    fs.rmSync(card.file('etc/osi-import.hold'));
    assert.equal(card.state(), 'confirmed');
    refused(card, 'confirmed after stage A');
  } finally { card.cleanup(); }
});

// ------------------------------------------------------------- whole boots

test('first boot of an imported card: check, defaults, settings and stage A in the order of the image', () => {
  const card = stageCard('ready');
  try {
    checkCopy(card, 'OSI_IMPORT CHECK_COPY OK\n', 0);
    card.write('usr/bin/osi-edge', card.read('usr/bin/osi-edge'), 0o755);
    card.write('data/osi-import/settings', `${SETTINGS_CLIENT.join('\n')}\n`);
    card.write('etc/init.d/osi-identityd', '#!/bin/sh\necho "identityd $1" >>"$OSI_TEST_ROOT/calls"\n', 0o755);
    card.defaults(CHECK, '94_osi_identityd_enable', '96_osi_server_config', AP, '99_set_hostname', '99_set_sx1301_gateway_id');
    card.applyDefaults();
    assert.deepEqual(fs.readdirSync(card.file('etc/uci-defaults')), ['94_osi_identityd_enable'], 'only the identity daemon waits');
    assert.equal(card.values()['system.@system[0].hostname'], 'chirpstack-00aabb');
    assert.equal(card.values()['osi-server.cloud.device_eui'], EUI);
    bootstrap(card);
    assert.deepEqual(card.lines('log'), [WAIT_LINE, 'osi-bootstrap OSI_IMPORT STAGE_A OK']);
    assert.equal(card.state(), 'held');
    // Reboot while held: nothing to do and nothing changes.
    const before = card.values();
    card.applyDefaults();
    bootstrap(card);
    assert.deepEqual([card.values(), card.read('calls'), card.state()], [before, '', 'held']);
    // A person confirms: osi-edge removes the hold. The next boot is ordinary.
    fs.rmSync(card.file('etc/osi-import.hold'));
    assert.equal(card.state(), 'confirmed');
    card.applyDefaults();
    assert.deepEqual(card.lines('calls'), ['identityd enable', 'identityd start', 'identityd ready']);
    assert.deepEqual(fs.readdirSync(card.file('etc/uci-defaults')), []);
  } finally { card.cleanup(); }
});

test('first boot of a refused card: stage A does not run', () => {
  const card = stageCard('ready');
  try {
    checkCopy(card, 'OSI_IMPORT REFUSED water_pending\n', 1);
    card.defaults(CHECK, AP);
    card.applyDefaults();
    assert.deepEqual(fs.readdirSync(card.file('etc/uci-defaults')), [CHECK, AP]);
    bootstrap(card);
    assert.deepEqual([card.state(), card.read('calls'), importLines(card)], ['ready', '', []]);
  } finally { card.cleanup(); }
});

test('both profiles ship the same import files', () => {
  assert.equal(fs.realpathSync(PI4), fs.realpathSync(OVERLAY));
  for (const name of [LIB, `etc/uci-defaults/${CHECK}`, `etc/uci-defaults/${AP}`, 'etc/uci-defaults/94_osi_identityd_enable',
    'etc/uci-defaults/99_set_hostname', 'etc/uci-defaults/99_set_sx1301_gateway_id', 'etc/init.d/osi-identityd']) {
    assert.deepEqual(fs.readFileSync(path.join(PI4, name)), fs.readFileSync(path.join(OVERLAY, name)), name);
  }
});
