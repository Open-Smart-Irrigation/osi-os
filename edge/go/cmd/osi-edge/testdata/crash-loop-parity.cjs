'use strict';

// Runs the pinned osi-health-helper's registerStartup and readCrashState on
// disposable files at controlled times and prints what each step returned
// and left on disk. Usage: node crash-loop-parity.cjs <helper> <scratch>,
// the cases as JSON on stdin. Every file operation must stay inside scratch.
const fs = require('node:fs');
const path = require('node:path');

const [helperPath, scratch] = process.argv.slice(2);
const cases = JSON.parse(fs.readFileSync(0, 'utf8'));
// Loading the helper reads its source; from here on, files only in scratch.
const helper = require(helperPath);
if (!path.isAbsolute(scratch) || path.resolve(scratch) !== scratch || scratch === '/' || scratch === '/data' || scratch.startsWith('/data/')) {
  throw new Error('scratch must be an absolute private directory: ' + scratch);
}
for (const name of ['readFileSync', 'writeFileSync', 'renameSync', 'mkdirSync', 'rmSync', 'lstatSync']) {
  const real = fs[name];
  fs[name] = function (target, ...rest) {
    for (const p of [target, name === 'renameSync' ? rest[0] : scratch]) {
      // Resolved first, so a '..' in a path cannot leave the scratch.
      const at = typeof p === 'string' ? path.resolve(p) : '';
      if (!(at === scratch || at.startsWith(scratch + '/'))) {
        throw new Error('crash-loop parity: ' + name + ' outside the scratch directory: ' + p);
      }
    }
    return real.call(fs, target, ...rest);
  };
}

function state(p) {
  let info;
  try { info = fs.lstatSync(p); } catch (e) { if (e.code === 'ENOENT') return { kind: 'absent' }; throw e; }
  if (info.isDirectory()) return { kind: 'dir' };
  return { kind: 'file', mode: info.mode & 0o777, content: fs.readFileSync(p, 'utf8') };
}

const realNow = Date.now;
const out = [];
for (const c of cases) {
  const root = path.join(scratch, c.name);
  const data = path.join(root, 'data');
  const file = path.join(data, 'node-red-crash-count');
  fs.mkdirSync(c.data === false ? root : data, { recursive: true });
  if (c.file && c.file.dir) {
    fs.mkdirSync(file);
    if (c.file.nonEmpty) fs.writeFileSync(path.join(file, 'keep'), 'keep');
  } else if (typeof c.file === 'string') fs.writeFileSync(file, c.file);
  if (c.tmpDir) fs.mkdirSync(file + '.tmp');
  const steps = [];
  for (const step of c.steps) {
    Date.now = () => step.now;
    let result;
    try {
      result = step.op === 'register'
        ? helper.registerStartup({ crashFilePath: file })
        : helper.readCrashState({ crashFilePath: file });
    } finally {
      Date.now = realNow;
    }
    steps.push({ result, file: state(file), tmp: state(file + '.tmp') });
  }
  out.push({ name: c.name, steps });
}
process.stdout.write(JSON.stringify(out));
