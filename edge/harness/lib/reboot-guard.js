'use strict';
// No harness run may reboot or power off the host. 0.9's POST
// /api/system/reboot answers 200 and runs cp.exec('reboot') 3 s later, a
// PATH lookup (flows.json sys-reboot-fn); legacy mode checks no role.
//
// stubPath: every oracle gets a run-local directory of stubs that exit 1,
// first on its PATH, and does not start unless each name resolves to its
// stub under exactly that PATH.
//
// rebootAccepted / refuseRebootStep: a 2xx answer from /api/system/reboot
// stops the backend at once, and the recording or replay writes nothing.
const fs = require('node:fs'), path = require('node:path');
const { spawnSync } = require('node:child_process');

const STUB_NAMES = ['reboot', 'poweroff', 'halt', 'shutdown'];
const stubText = (name) => '#!/bin/sh\necho "harness stub: ' + name + ' refused" >&2\nexit 1\n';

// Throws unless every name resolves, under PATH, to the stub in dir.
function checkStubPath(dir, PATH) {
  for (const name of STUB_NAMES) {
    const want = path.join(dir, name);
    const r = spawnSync('/bin/sh', ['-c', 'command -v -- "$1"', 'sh', name], { encoding: 'utf8', env: { PATH } });
    const got = r.status === 0 ? r.stdout.trim() : '';
    if (got !== want) throw new Error('refused to start the oracle: ' + name + ' resolves to ' + (got || 'nothing') + ', not ' + want);
    const stat = fs.statSync(want);
    if (!stat.isFile() || (stat.mode & 0o111) === 0 || fs.readFileSync(want, 'utf8') !== stubText(name)) {
      throw new Error('refused to start the oracle: ' + want + ' is not the harness stub');
    }
  }
}

// Writes the stubs under run and returns the oracle's PATH.
function stubPath(run, basePath = process.env.PATH) {
  const dir = path.join(fs.realpathSync(run), 'reboot-stubs');
  fs.mkdirSync(dir, { recursive: true });
  for (const name of STUB_NAMES) {
    const file = path.join(dir, name);
    fs.rmSync(file, { force: true });
    fs.writeFileSync(file, stubText(name), { mode: 0o755 });
  }
  const PATH = basePath ? dir + path.delimiter + basePath : dir;
  checkStubPath(dir, PATH);
  return PATH;
}

// The step's id and status when it is a 2xx answer from the reboot route.
function rebootAccepted(rec) {
  const p = rec && rec.request && rec.request.path;
  const status = rec && rec.response && rec.response.status;
  if (typeof p !== 'string' || !(status >= 200 && status < 300)) return null;
  const route = p.split(/[?#]/)[0].replace(/\/+$/, '').toLowerCase();
  return route === '/api/system/reboot' ? rec.id + ' answered ' + status : null;
}

class RebootAccepted extends Error {}

// For a step hook: on a 2xx reboot answer, kill the backend and throw.
function refuseRebootStep(rec, kill) {
  const why = rebootAccepted(rec);
  if (!why) return;
  kill();
  throw new RebootAccepted('reboot request accepted: ' + why);
}

module.exports = { STUB_NAMES, stubText, checkStubPath, stubPath, rebootAccepted, RebootAccepted, refuseRebootStep };
