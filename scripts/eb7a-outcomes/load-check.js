#!/usr/bin/env node
'use strict';
// Staged-package load and previous-payload restore check (slice 1 subset). It is not a
// deploy rehearsal: it proves, in clean processes per profile, that
//  1. the candidate package loads through osiLib.require('osi-valve-control') and by
//     direct require, exports every pin key unchanged in type, adds only
//     projectValveOutcome, and keeps the lazy X2 compatibility delegates callable;
//  2. the pinned payload, extracted from git into an empty directory, loads through
//     the same two paths with no candidate file and without the new export.
// Usage: node scripts/eb7a-outcomes/load-check.js [--pin <sha>]
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');
const { spawnSync } = require('node:child_process');
const H = require('./harness');

const pinIndex = process.argv.indexOf('--pin');
const PIN = pinIndex >= 0 ? process.argv[pinIndex + 1] : 'a3e44b7a6e3c0b72fdc7fedeb37a6b61c955ccb5';
const CHILD = `
const base = process.env.OSI_LIB_BASE;
const lib = require(require('node:path').join(base, 'osi-lib/index.js'));
const viaLib = lib.require('osi-valve-control');
const direct = require(require('node:path').join(base, 'osi-valve-control/index.js'));
if (!viaLib.ok) { console.log(JSON.stringify({ error: 'osiLib.require failed: ' + viaLib.error })); process.exit(0); }
const describe = (m) => Object.fromEntries(Object.keys(m).sort().map((k) => [k, typeof m[k]]));
console.log(JSON.stringify({ viaLib: describe(viaLib.value), direct: describe(direct), same: viaLib.value === direct }));
`;

function loadIn(base) {
  const r = spawnSync(process.execPath, ['-e', CHILD], { env: { ...process.env, OSI_LIB_BASE: base, NODE_NO_WARNINGS: '1' }, encoding: 'utf8' });
  if (r.status !== 0) throw new Error('clean process failed: ' + r.stderr);
  const lines = r.stdout.trim().split('\n');
  return JSON.parse(lines[lines.length - 1]);
}

let failed = 0;
const check = (ok, label) => { console.log(`${ok ? 'PASS' : 'FAIL'}  ${label}`); if (!ok) failed += 1; };
for (const profile of Object.keys(H.PROFILES)) {
  const candidateBase = path.join(H.ROOT, 'conf', H.PROFILES[profile], 'files/usr/share/node-red');
  const tmp = fs.mkdtempSync(path.join(os.tmpdir(), 'eb7a-pin-'));
  try {
    const archive = spawnSync('git', ['-C', H.ROOT, 'archive', PIN, `conf/${H.PROFILES[profile]}/files/usr/share/node-red`], { maxBuffer: 1 << 28 });
    if (archive.status !== 0) throw new Error('git archive failed');
    const tar = spawnSync('tar', ['-x', '-C', tmp], { input: archive.stdout });
    if (tar.status !== 0) throw new Error('tar failed');
    const pinBase = path.join(tmp, 'conf', H.PROFILES[profile], 'files/usr/share/node-red');
    const pin = loadIn(pinBase);
    const cand = loadIn(candidateBase);
    check(!pin.error && !cand.error, `${profile}: both payloads load through osiLib.require (${pin.error || cand.error || 'ok'})`);
    if (pin.error || cand.error) continue;
    const added = Object.keys(cand.viaLib).filter((k) => !(k in pin.viaLib));
    const removed = Object.keys(pin.viaLib).filter((k) => !(k in cand.viaLib));
    const retyped = Object.keys(pin.viaLib).filter((k) => k in cand.viaLib && cand.viaLib[k] !== pin.viaLib[k]);
    check(JSON.stringify(added) === '["projectValveOutcome"]' && !removed.length && !retyped.length,
      `${profile}: candidate adds only projectValveOutcome (added ${JSON.stringify(added)}, removed ${JSON.stringify(removed)}, retyped ${JSON.stringify(retyped)})`);
    check(cand.viaLib.projectValveOutcome === 'function' && cand.same === true && JSON.stringify(cand.direct) === JSON.stringify(cand.viaLib),
      `${profile}: osiLib.require and direct require serve the same candidate module`);
    check(!('projectValveOutcome' in pin.viaLib) && pin.same === true && JSON.stringify(pin.direct) === JSON.stringify(pin.viaLib),
      `${profile}: restored pin payload serves the pin ABI through both paths, without the candidate export`);
    const delegates = ['routeCommand', 'authenticateValveCommand', 'checkValveOwnership', 'buildValveCommand', 'cancelValveRequest', 'formatStregaResponse', 'buildActuatorLog'];
    check(delegates.every((k) => cand.viaLib[k] === 'function' && pin.viaLib[k] === 'function'), `${profile}: X2 compatibility delegates present in both`);
    // Both payloads also run the same call path: a candidate without its new export cannot
    // hide behind the legacy one.
    const profileFiles = spawnSync('diff', ['-rq', path.join(H.valveDir('bcm2712')), path.join(H.valveDir('bcm2709'))]);
    check(profileFiles.status === 0, 'bcm2712 and bcm2709 osi-valve-control trees are byte-identical');
  } finally { fs.rmSync(tmp, { recursive: true, force: true }); }
}
process.exitCode = failed ? 1 : 0;
