'use strict';
// lib/reboot-guard.js with synthetic inputs only: stub directories, fake
// commands that are never a real reboot, and fake step records. Nothing here
// starts an oracle or sends a reboot request.
const test = require('node:test');
const assert = require('node:assert');
const fs = require('node:fs'), os = require('node:os'), path = require('node:path');
const { spawnSync } = require('node:child_process');
const guard = require('../lib/reboot-guard');

const HARNESS = path.join(__dirname, '..');
const tmp = () => fs.realpathSync(fs.mkdtempSync(path.join(os.tmpdir(), 'reboot-guard-')));
const resolve = (name, PATH) => spawnSync('/bin/sh', ['-c', 'command -v -- "$1"', 'sh', name], { encoding: 'utf8', env: { PATH } }).stdout.trim();

test('stubPath puts four stubs that exit 1 first on the oracle PATH', () => {
  const run = tmp();
  const PATH = guard.stubPath(run, '/usr/bin:/bin');
  const dir = path.join(run, 'reboot-stubs');
  assert.strictEqual(PATH, dir + ':/usr/bin:/bin');
  assert.deepStrictEqual(guard.STUB_NAMES, ['reboot', 'poweroff', 'halt', 'shutdown']);
  for (const name of guard.STUB_NAMES) {
    const stub = path.join(dir, name);
    assert.strictEqual(resolve(name, PATH), stub);
    // The stub itself, by absolute path: never a PATH lookup.
    const r = spawnSync(stub, [], { encoding: 'utf8', env: {} });
    assert.strictEqual(r.status, 1);
    assert.match(r.stderr, new RegExp('harness stub: ' + name + ' refused'));
  }
});

test('checkStubPath refuses a PATH where a stub is shadowed, missing or altered', () => {
  const run = tmp();
  const PATH = guard.stubPath(run, '');
  const dir = path.join(run, 'reboot-stubs');
  // A fake command earlier on PATH; it would only exit 0, and is never run.
  const fake = path.join(run, 'fake-bin');
  fs.mkdirSync(fake);
  fs.writeFileSync(path.join(fake, 'reboot'), '#!/bin/sh\nexit 0\n', { mode: 0o755 });
  assert.throws(() => guard.checkStubPath(dir, fake + ':' + PATH), /reboot resolves to .*fake-bin\/reboot/);
  const empty = path.join(run, 'empty');
  fs.mkdirSync(empty);
  assert.throws(() => guard.checkStubPath(dir, empty), /reboot resolves to nothing/);
  fs.writeFileSync(path.join(dir, 'halt'), '#!/bin/sh\nexit 0\n', { mode: 0o755 });
  assert.throws(() => guard.checkStubPath(dir, PATH), /halt is not the harness stub/);
  fs.chmodSync(path.join(dir, 'halt'), 0o644);
  fs.writeFileSync(path.join(dir, 'halt'), guard.stubText('halt'));
  assert.throws(() => guard.checkStubPath(dir, PATH), /halt resolves to nothing/);
  // stubPath writes them again.
  assert.strictEqual(guard.stubPath(run, ''), PATH);
});

const rec = (p, status) => ({ id: 's/x', request: { method: 'POST', path: p }, response: { status } });

test('rebootAccepted flags only a 2xx answer from the reboot route', () => {
  for (const p of ['/api/system/reboot', '/API/System/Reboot/', '/api/system/reboot?now=1', '/api/system/reboot#x']) {
    assert.strictEqual(guard.rebootAccepted(rec(p, 200)), 's/x answered 200', p);
  }
  assert.strictEqual(guard.rebootAccepted(rec('/api/system/reboot', 204)), 's/x answered 204');
  for (const status of [199, 300, 401, 403, 404, 500, undefined]) assert.strictEqual(guard.rebootAccepted(rec('/api/system/reboot', status)), null);
  for (const p of ['/api/system/settings', '/api/system/reboots', '/x/api/system/reboot']) assert.strictEqual(guard.rebootAccepted(rec(p, 200)), null);
  assert.strictEqual(guard.rebootAccepted({ id: 't', kind: 'timer', request: { timer: 'x' } }), null);
  assert.strictEqual(guard.rebootAccepted(null), null);
});

test('refuseRebootStep kills the backend and throws on an accepted reboot', () => {
  let kills = 0;
  const kill = () => { kills++; };
  guard.refuseRebootStep(rec('/api/system/reboot', 401), kill);
  guard.refuseRebootStep(rec('/api/health', 200), kill);
  assert.strictEqual(kills, 0);
  assert.throws(() => guard.refuseRebootStep(rec('/api/system/reboot', 200), kill), guard.RebootAccepted);
  assert.strictEqual(kills, 1);
});

// Every file that names the oracle entry point in code. Each must launch it
// with PATH from stubPath; any other file that names it fails the scan, so a
// new launcher (or a copy of one) has to be added here and guarded.
const LAUNCHERS = ['edge/harness/lib/backend.js', 'edge/harness/lib/mutate-backend.js', 'edge/harness/census/generate.js', 'edge/boot/parity.js'];
const EXEMPT = ['edge/harness/oracle-node-red.js', 'edge/harness/test/reboot-guard.test.js'];
const CODE = /\.(c|m)?js$|\.ts$|\.sh$|\.py$|\.go$|\.ya?ml$/;
const comment = (line) => /^\s*(\/\/|\/?\*|#)/.test(line);

// Problems with the oracle launches under root, as relative-path messages.
function launchProblems(root, launchers = LAUNCHERS, exempt = EXEMPT) {
  const problems = [];
  const walk = (dir) => {
    for (const e of fs.readdirSync(dir, { withFileTypes: true })) {
      if (e.name === 'node_modules' || e.name === '.git') continue;
      const abs = path.join(dir, e.name);
      if (e.isDirectory()) walk(abs);
      else if (e.isFile() && CODE.test(e.name)) check(path.relative(root, abs).split(path.sep).join('/'), abs);
    }
  };
  const check = (rel, abs) => {
    if (exempt.includes(rel)) return;
    const src = fs.readFileSync(abs, 'utf8');
    if (!src.includes('oracle-node-red')) return;
    let at = 0;
    const uses = [];
    for (const line of src.split('\n')) {
      if (line.includes('oracle-node-red') && !comment(line)) uses.push(at);
      at += line.length + 1;
    }
    if (!uses.length) return;
    if (!launchers.includes(rel)) { problems.push(rel + ': names the oracle outside the guarded launchers'); return; }
    if (uses.length !== 1) { problems.push(rel + ': ' + uses.length + ' oracle references, want 1'); return; }
    // The reference sits on the spawn line itself.
    const spawnAt = src.indexOf('spawn(', uses[0]);
    if (spawnAt < 0 || src.slice(uses[0], spawnAt).includes('\n') || src.indexOf('oracle-node-red', spawnAt) > src.indexOf('\n', spawnAt)) {
      problems.push(rel + ': the oracle reference is not a spawn argument'); return;
    }
    const block = src.slice(spawnAt, src.indexOf('});', spawnAt));
    const short = /[{,]\s*PATH\s*([,}])/.exec(block);
    if (!short) problems.push(rel + ': spawn env has no PATH shorthand');
    if (/PATH\s*:/.test(block) || block.includes('process.env.PATH')) problems.push(rel + ': spawn env sets PATH other than from stubPath');
    if (short && block.slice(short.index + short[0].length).includes('...')) problems.push(rel + ': a spread follows PATH in the spawn env');
    const before = src.slice(0, spawnAt);
    const decl = before.lastIndexOf('const PATH = ');
    if (decl < 0 || !before.startsWith('const PATH = stubPath(', decl)) problems.push(rel + ': PATH is not stubPath(...) before the spawn');
    else if (/\bPATH\s*=[^=]/.test(before.slice(decl + 'const PATH = '.length))) problems.push(rel + ': PATH is reassigned before the spawn');
  };
  walk(root);
  return problems;
}

test('every oracle spawn in the repository uses the guard', () => {
  const root = path.join(HARNESS, '../..');
  assert.deepStrictEqual(launchProblems(root), []);
  for (const rel of LAUNCHERS) assert.match(fs.readFileSync(path.join(root, rel), 'utf8'), /require\([^)]*reboot-guard'\)/, rel);
});

test('the scan flags a bypassing launcher in a fake tree', () => {
  const root = tmp();
  const put = (rel, text) => { fs.mkdirSync(path.dirname(path.join(root, rel)), { recursive: true }); fs.writeFileSync(path.join(root, rel), text); };
  const spawnOf = (env) => "const child = spawn(node, [path.join(ROOT, 'edge/harness/oracle-node-red.js')], {\n  env: " + env + ",\n});\n";
  put('a/good.js', "const PATH = stubPath(run);\n" + spawnOf("{ HOME: run, PATH }"));
  put('a/comment.js', "// starts edge/harness/oracle-node-red.js elsewhere\n");
  assert.deepStrictEqual(launchProblems(root, ['a/good.js'], []), []);
  const bad = {
    'a/raw.js': spawnOf("{ PATH: process.env.PATH, HOME: run }"),
    'a/spread.js': "const PATH = stubPath(run);\n" + spawnOf("{ PATH, ...extra }"),
    'a/reassigned.js': "const PATH = stubPath(run);\nPATH = process.env.PATH;\n" + spawnOf("{ PATH }"),
    'a/inherit.js': "const PATH = stubPath(run);\n" + spawnOf("process.env"),
  };
  for (const [rel, text] of Object.entries(bad)) put(rel, text);
  put('b/unlisted.js', "const ORACLE = 'oracle-node-red.js';\nexecFile(node, [ORACLE]);\n");
  put('b/ci.yml', "run: node edge/harness/oracle-node-red.js\n");
  const got = launchProblems(root, ['a/good.js', ...Object.keys(bad)], []);
  for (const rel of Object.keys(bad)) assert.ok(got.some((p) => p.startsWith(rel + ': ')), rel + ' not flagged: ' + got.join('; '));
  assert.ok(got.includes('b/unlisted.js: names the oracle outside the guarded launchers'), got.join('; '));
  assert.ok(got.includes('b/ci.yml: names the oracle outside the guarded launchers'), got.join('; '));
  assert.ok(!got.some((p) => p.startsWith('a/good.js') || p.startsWith('a/comment.js')), got.join('; '));
});

test('the recorder refuses an accepted reboot before it writes', () => {
  const read = (f) => fs.readFileSync(path.join(HARNESS, f), 'utf8');
  assert.match(read('lib/backend.js'), /\.\.\.extraEnv, PATH \}/);
  const record = read('record.js');
  assert.match(record, /refuseRebootStep\(record, \(\) => backend\.child\.kill\('SIGKILL'\)\)/);
  const refusedAt = record.indexOf('  if (refused) {');
  assert.ok(refusedAt > 0);
  for (const write of ['commitRecording(', "'compare.json'", 'out.meta = {']) {
    assert.ok(record.indexOf(write) > refusedAt, write + ' must come after the refusal');
  }
});

test('the oracle leaves this machine\'s /sys and /proc behind before it loads another module', () => {
  const source = fs.readFileSync(path.join(HARNESS, 'oracle-node-red.js'), 'utf8');
  const required = [...source.matchAll(/require\('([^']+)'\)/g)].map((m) => m[1]);
  assert.strictEqual(required.find((name) => !name.startsWith('node:')), './lib/host-fs');
  assert.match(source, /^require\('\.\/lib\/host-fs'\)\.isolateOracle\(RUN, /m);
});
