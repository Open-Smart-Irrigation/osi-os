import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { createHash } from 'node:crypto';
import { mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { createRequire } from 'node:module';
import { tmpdir } from 'node:os';
import { join } from 'node:path';

const [mode, repo, oracle, ...extra] = process.argv.slice(2);
if (!['--generate', '--check'].includes(mode) || !repo || !/^[a-f0-9]{40}$/.test(oracle ?? '') || extra.length) {
  throw new Error('usage: node sdi12_public_probe_profiles_catalog.mjs (--generate|--check) <osi-os-repo> <oracle-commit-sha>');
}

function git(...args) {
  return execFileSync('git', ['--no-replace-objects', '-C', repo, ...args]);
}

function readBoardProfiles(board, staging) {
  const source = `conf/full_raspberrypi_bcm27xx_${board}/files/usr/share/node-red`;
  const boardDir = join(staging, board);
  for (const name of ['osi-sdi12-normalize', 'osi-matric-potential']) {
    const moduleDir = join(boardDir, name);
    mkdirSync(moduleDir, { recursive: true });
    writeFileSync(join(moduleDir, 'index.js'), git('cat-file', 'blob', `${oracle}:${source}/${name}/index.js`));
  }
  const require = createRequire(import.meta.url);
  const profiles = require(join(boardDir, 'osi-sdi12-normalize', 'index.js')).listProfiles();
  assert(Array.isArray(profiles) && profiles.length > 0, `${board} returned no public profiles`);
  return Buffer.from(JSON.stringify(profiles));
}

// foundation/1.0 has no Node-RED payload under bcm2712.
function hasBoardModules(board) {
  return git('ls-tree', '--name-only', oracle, `conf/full_raspberrypi_bcm27xx_${board}/files/usr/share/node-red/osi-sdi12-normalize/index.js`).length > 0;
}

function sha256(bytes) {
  return createHash('sha256').update(bytes).digest('hex');
}

function verifyAsset(actual, expected, pinnedHash) {
  assert(actual.equals(expected), 'embedded SDI-12 public catalog bytes differ from listProfiles()');
  assert.equal(sha256(actual), pinnedHash, 'SDI-12 public catalog SHA-256 differs from the Go pin');
}

assert.equal(git('cat-file', '-t', oracle).toString().trim(), 'commit');
const staging = mkdtempSync(join(tmpdir(), 'osi-sdi12-public-catalog-'));
try {
  const canonical = readBoardProfiles('bcm2709', staging);
  const both = hasBoardModules('bcm2712');
  if (both) {
    assert(readBoardProfiles('bcm2712', staging).equals(canonical), 'bcm2712 and bcm2709 listProfiles() bytes differ');
  }

  if (mode === '--generate') {
    process.stdout.write(canonical);
    process.stderr.write(`SDI-12 public catalog SHA-256 ${sha256(canonical)}\n`);
  } else {
    const asset = readFileSync(new URL('./sdi12_public_probe_profiles_catalog.json', import.meta.url));
    const goSource = readFileSync(new URL('./sdi12_public_probe_profiles_catalog.go', import.meta.url), 'utf8');
    const pin = goSource.match(/^const sdi12PublicProbeProfilesSHA256 = "([a-f0-9]{64})"$/m);
    assert(pin, 'missing Go SHA-256 pin for the SDI-12 public catalog');
    verifyAsset(asset, canonical, pin[1]);

    const changed = JSON.parse(asset);
    changed[0].label += ' (drift control)';
    const mutated = Buffer.from(JSON.stringify(changed));
    assert.throws(() => verifyAsset(mutated, canonical, pin[1]), /bytes differ from listProfiles/);
    assert.throws(() => verifyAsset(mutated, mutated, pin[1]), /SHA-256 differs from the Go pin/);
    process.stdout.write(`SDI-12 public catalog matches ${both ? 'both boards' : 'bcm2709'} at ${oracle}. Mutation rejected by parity and digest checks.\n`);
  }
} finally {
  rmSync(staging, { recursive: true, force: true });
}
