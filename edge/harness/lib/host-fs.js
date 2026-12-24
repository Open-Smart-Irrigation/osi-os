'use strict';
// Synthetic /sys and /proc for one harness run, below <run>/sys and
// <run>/proc. No backend of a run with a host sees the machine's own.
//
// A scenario opts in with a "host" object, {image path: content} laid over
// DEFAULT_HOST; a {"host": {...}} step changes files between steps.
// checkScenario() refuses a malformed one, a step that needs the host without
// one, and a step that reaches for the test hooks, before anything starts.
//
// The Node-RED oracle is isolated in every run (isolateOracle), because the
// release-smoke runtime reads the boot id and uptime as it loads. The path
// functions of node:fs and node:fs/promises are redirected and get the resolved
// path, which has no link left in it. A path whose links leave the synthetic
// trees at any point, or reach the machine's /sys or /proc from elsewhere,
// fails with ENOTDIR. What the run does not hold is ENOENT. Not covered: what
// Node and V8 read natively, and another process that swaps a directory for a
// link while a call runs.
//
// A command backend maps both roots below OSI_EDGE_DATA_ROOT itself; with a
// host it also starts in a mount namespace where the synthetic trees are
// /sys and /proc (confine).
const fs = require('node:fs'), os = require('node:os'), path = require('node:path');
const { fileURLToPath } = require('node:url');
const TIMERS = require('../timers.json');

const HOST_ROOT = /^\/(sys|proc)(\/|$)/;
// The roots themselves are mount points (confine) and never replaced.
const HOST_FILE = /^\/(sys|proc)\/./;

// What a Pi 5 shows, reduced to the files the 0.9 flows and the Go backend
// use. fan.go and osi-health-helper find the fan by its hwmon name and by the
// type below thermal_zone0/cdev0, which sysfs links to cooling_device0.
const ZONE = '/sys/class/thermal/thermal_zone0';
const COOLING = '/sys/class/thermal/cooling_device0';
const DEFAULT_HOST = {
  [ZONE + '/type']: 'cpu-thermal\n',
  [ZONE + '/temp']: '55000\n',
  [ZONE + '/mode']: 'enabled\n',
  [ZONE + '/policy']: 'step_wise\n',
  [ZONE + '/available_policies']: 'step_wise user_space \n',
  [COOLING + '/type']: 'pwm-fan\n',
  [COOLING + '/cur_state']: '1\n',
  [COOLING + '/max_state']: '4\n',
  '/sys/class/hwmon/hwmon0/name': 'cpu_thermal\n',
  '/sys/class/hwmon/hwmon1/name': 'pwmfan\n',
  '/sys/class/hwmon/hwmon1/pwm1': '75\n',
  '/sys/class/hwmon/hwmon1/pwm1_enable': '1\n',
  '/sys/devices/platform/soc/soc:firmware/get_throttled': '0\n',
  '/proc/meminfo': 'MemTotal:        8000000 kB\nMemFree:         1000000 kB\nMemAvailable:    6000000 kB\n',
  '/proc/loadavg': '0.25 0.50 0.75 1/200 1234\n',
  '/proc/stat': 'cpu  4 0 4 40 0 0 0 0 0 0\ncpu0 1 0 1 10 0 0 0 0 0 0\ncpu1 1 0 1 10 0 0 0 0 0 0\ncpu2 1 0 1 10 0 0 0 0 0 0\ncpu3 1 0 1 10 0 0 0 0 0 0\n',
  '/proc/uptime': '86400.00 345600.00\n',
  '/proc/sys/kernel/random/boot_id': '10c00000-0000-4000-8000-000000000001\n',
};

const isPlainObject = (v) => v !== null && typeof v === 'object' && !Array.isArray(v);

function checkFiles(files, what) {
  if (!isPlainObject(files)) throw new Error(what + ': "host" must be an object of files');
  for (const [image, value] of Object.entries(files)) {
    if (!HOST_FILE.test(image) || path.posix.normalize(image) !== image || image.endsWith('/')) throw new Error(what + ': not a /sys or /proc file: ' + image);
    if (typeof value === 'string' || value === null) continue;
    if (!isPlainObject(value) || value.unreadable !== true || Object.keys(value).length !== 1) {
      throw new Error(what + ': a host value must be a string, null or {"unreadable": true}: ' + image);
    }
  }
}

// The timers and routes that read or write the host.
const HOST_TIMERS = new Set(['fan-thermal-safety', 'cloud-heartbeat']);
const HOST_ROUTE = /^\/+api\/+system\/+(fan|stats)\/*$/i;
// The harness's own hooks into a command backend (lib/backend.js).
const HOOK_ROUTE = /^\/+__test(\/|$)/i;

// Every path a request target can stand for: as written, without the origin
// of its absolute form (even when WHATWG URL rejects an out-of-range port or
// authority that Go's net/url still parses), without dot segments, and
// unescaped, in any order. Only ASCII is unescaped: URL would escape anything
// else again, and longer.
const AUTHORITY_PREFIX = /^(?:[a-z][a-z0-9+.-]*:)?\/\/[^/?#]*/i;
function spellings(target) {
  const found = new Set([target.split('?')[0], target.split(/[?#]/)[0]]);
  for (const p of found) { // also visits what is added
    try { found.add(new URL(p, 'http://x').pathname); } catch { /* authority strip + normalize below still inspects the path */ }
    if (AUTHORITY_PREFIX.test(p)) {
      const rest = p.replace(AUTHORITY_PREFIX, '');
      found.add(rest.startsWith('/') ? rest : '/' + rest);
    }
    if (p.startsWith('/')) found.add(path.posix.normalize(p));
    found.add(p.replace(/%([0-7][0-9a-f])/gi, (_, hex) => String.fromCharCode(parseInt(hex, 16))));
  }
  return [...found];
}

// Runs before any process of the scenario starts, and again for each step list.
function checkScenario({ host, steps }) {
  if (host !== undefined) checkFiles(host, 'scenario');
  for (const step of steps) {
    const what = 'step ' + step.id;
    if (step.timer !== undefined) {
      if (typeof step.timer !== 'string') throw new Error(what + ': "timer" must be a string');
      if (step.timer.startsWith('_') || !Object.hasOwn(TIMERS, step.timer)) throw new Error(what + ': not a timer of timers.json: ' + step.timer);
    }
    if (step.http !== undefined && (!isPlainObject(step.http) || typeof step.http.path !== 'string')) throw new Error(what + ': "http.path" must be a string');
    if (step.host !== undefined) checkFiles(step.host, what);
    const paths = step.http === undefined ? [] : spellings(step.http.path);
    if (paths.some((p) => HOOK_ROUTE.test(p))) throw new Error(what + ': a scenario request must not use the /__test/ hooks');
    const needsHost = step.host !== undefined || HOST_TIMERS.has(step.timer) || paths.some((p) => HOST_ROUTE.test(p));
    if (host === undefined && needsHost) throw new Error(what + ' uses /sys or /proc: the scenario needs a "host" object');
  }
}

const isSynthetic = (root, p) => p.startsWith(root + '/') && HOST_ROOT.test(p.slice(root.length));

// Follows every link of an absolute path the way the kernel does and returns
// the real path, or null when it may not be used. Once inside the synthetic
// trees of root every component must stay there, so a link that goes out and
// comes back in is refused as well; an absolute link has to name a tree in
// full. The machine's own /sys and /proc are never touched, not even by lstat.
// Bytes that are not UTF-8 decode to U+FFFD, and the path looked up here would
// not be the one the kernel follows: any name with that character is refused.
const { lstatSync, readlinkSync } = fs;
function realTarget(root, file) {
  if (file.includes('\ufffd')) return null;
  let current = '/', entered = false, links = 0;
  const rest = file.split('/');
  while (rest.length) {
    const name = rest.shift();
    if (name === '' || name === '.') continue;
    const next = name === '..' ? path.dirname(current) : path.join(current, name);
    if (HOST_ROOT.test(next)) return null;
    if (entered && !isSynthetic(root, next)) return null;
    entered ||= isSynthetic(root, next);
    let link = null;
    try {
      if (lstatSync(next).isSymbolicLink()) link = readlinkSync(next, 'utf8');
    } catch (error) {
      // The operation itself reports a missing part. Anything else hides what
      // is there; outside the trees the kernel stops at the same place.
      if (entered && error.code !== 'ENOENT' && error.code !== 'ENOTDIR') return null;
    }
    if (link === null) { current = next; continue; }
    if (++links > 40 || link.includes('\ufffd')) return null;
    if (link.startsWith('/')) {
      current = '/';
      if (entered) {
        if (!isSynthetic(root, link)) return null;
        current = root + link.slice(root.length).match(/^\/[^/]+/)[0];
        link = link.slice(current.length);
      }
    }
    rest.unshift(...link.split('/'));
  }
  return current;
}

// The path for an operation on a directory entry itself, such as unlink: the
// last component is not followed, but everything it points to must be allowed.
function realEntry(root, file) {
  const parent = realTarget(root, file) && realTarget(root, path.dirname(file));
  return parent && path.join(parent, path.basename(file));
}

// Writes files below run. A string is the content, null removes the path, and
// {"unreadable": true} makes reads fail: an empty directory (EISDIR), because
// mode bits do not stop a harness that runs as root. The file itself is
// replaced, never followed; a parent that is a link out of the run is refused.
function writeHost(run, files) {
  checkFiles(files, 'writeHost');
  const root = fs.realpathSync(run);
  for (const [image, value] of Object.entries(files)) {
    const parent = realTarget(root, path.dirname(root + image));
    if (parent === null) throw new Error('a link leaves the synthetic host: ' + image);
    const file = path.join(parent, path.basename(image));
    fs.rmSync(file, { recursive: true, force: true });
    if (value === null) continue;
    fs.mkdirSync(parent, { recursive: true });
    if (typeof value === 'string') fs.writeFileSync(file, value, { flag: 'wx' });
    else fs.mkdirSync(file);
  }
}

// The state a backend boots on.
function seedHost(run, files) {
  for (const root of ['sys', 'proc']) {
    fs.rmSync(path.join(run, root), { recursive: true, force: true });
    fs.mkdirSync(path.join(run, root));
  }
  writeHost(run, DEFAULT_HOST);
  fs.symlinkSync('../cooling_device0', path.join(run, ZONE, 'cdev0'));
  writeHost(run, files);
}

// Every entry of the synthetic host by image path, for the cassette. The type
// is a field of its own, and content that is not UTF-8 is kept as base64, so
// two different states never read the same. A directory is listed when empty.
function readHost(run) {
  const out = {};
  const content = (bytes) => {
    const utf8 = bytes.toString('utf8');
    return Buffer.from(utf8, 'utf8').equals(bytes) ? { utf8 } : { base64: bytes.toString('base64') };
  };
  const walk = (image) => {
    const names = fs.readdirSync(path.join(run, image));
    if (!names.length) out[image] = { type: 'dir' };
    for (const name of names) visit(image + '/' + name);
  };
  const visit = (image) => {
    const file = path.join(run, image), stat = fs.lstatSync(file);
    if (stat.isSymbolicLink()) out[image] = { type: 'symlink', target: content(fs.readlinkSync(file, { encoding: 'buffer' })) };
    else if (stat.isDirectory()) walk(image);
    else if (stat.isFile()) out[image] = { type: 'file', ...content(fs.readFileSync(file)) };
    else out[image] = { type: 'other', mode: stat.mode };
  };
  visit('/sys');
  visit('/proc');
  return out;
}

// The command line that runs command where /sys and /proc are run's synthetic
// trees. unshare, sh and setpriv replace each other, so the process keeps its
// pid and signals; without capabilities it cannot undo the mounts. A mount
// that fails ends it before the command starts.
const MOUNTS = 'mount --bind "$1/sys" /sys && mount --bind "$1/proc" /proc && shift && exec setpriv --bounding-set=-all --inh-caps=-all --ambient-caps=-all -- "$@"';
function confine(run, command) {
  return ['unshare', '--user', '--map-root-user', '--mount', '--', 'sh', '-c', MOUNTS, 'sh', fs.realpathSync(run), ...command];
}

// The functions whose second argument is a path as well, and those that act on
// a link itself. The names cover the Sync, callback and promise forms.
const TWO_PATHS = new Set(['rename', 'copyFile', 'cp', 'link', 'symlink']);
const ON_ENTRY = new Set(['lstat', 'readlink', 'unlink', 'rename', 'link', 'symlink', 'rm', 'rmdir', 'mkdir', 'mkdtemp', 'lchown', 'lchmod', 'lutimes']);

// Below a file, so every operation on it fails with ENOTDIR, mkdir -p too.
const REFUSED = '/dev/null/a-link-leaves-the-synthetic-host';

// A run without a "host" object gets the default /proc, an empty /sys and an
// uptime that advances, which the valve clock compares with the wall time.
function isolateOracle(run, hosted) {
  if (!hosted) seedHost(run, { '/sys/class': null, '/sys/devices': null });
  isolate(run, { uptimeRuns: !hosted });
}

function isolate(run, { uptimeRuns = false } = {}) {
  const root = fs.realpathSync(run);
  const { writeFileSync } = fs, started = process.hrtime.bigint();
  const rewrite = (p) => {
    const text = typeof p === 'string' ? p : p instanceof Uint8Array ? Buffer.from(p).toString()
      : p instanceof URL && p.protocol === 'file:' ? fileURLToPath(p) : null;
    if (text === null || text.includes('\0')) return { given: p };
    const absolute = path.resolve(text);
    if (HOST_ROOT.test(absolute)) return { given: root + absolute, file: root + absolute };
    // Not path.resolve: the kernel applies ".." after following a link.
    return { given: p, file: text.startsWith('/') ? text : process.cwd() + '/' + text };
  };
  const map = (p, onEntry) => {
    const { given, file } = rewrite(p);
    if (file === undefined) return given;
    const real = onEntry ? realEntry(root, file) : realTarget(root, file);
    if (real === null) return REFUSED;
    if (uptimeRuns && real === root + '/proc/uptime') {
      const seconds = parseFloat(DEFAULT_HOST['/proc/uptime']) + Number(process.hrtime.bigint() - started) / 1e9;
      writeFileSync(real, seconds.toFixed(2) + ' 0.00\n');
    }
    // In the trees only the resolved path is used, never the one given.
    return isSynthetic(root, real) ? real : given;
  };
  // These walk a directory with functions of their own, past the checks above:
  // refused where they follow links, and on the trees or a directory above.
  const holdsTrees = (p) => {
    const { file } = rewrite(p), real = file === undefined ? '' : realTarget(root, file);
    return real === null || isSynthetic(root, real) || (root + '/').startsWith(real === '/' ? real : real + '/');
  };
  const walks = (name, args) => name === 'glob' || (/^(readdir|opendir)$/.test(name) && args[1]?.recursive)
    || (name === 'cp' && (args[2]?.dereference || holdsTrees(args[0]) || holdsTrees(args[1])));
  // What a symlink says is text; it is checked when something follows it.
  const linkText = (p) => rewrite(p).given;
  const wrappers = new Map();
  const wrap = (fn, name) => {
    if (wrappers.has(fn)) return wrappers.get(fn);
    const base = name.replace(/Sync$/, '');
    const wrapped = function (...args) {
      // The heartbeat's disk figure. The release-smoke runtime relocates only
      // paths below /data/, so this one would reach the machine's own /data.
      if (base === 'statfs' && args[0] === '/data') args[0] = root + '/data';
      if (args.length) args[0] = walks(base, args) ? REFUSED : base === 'symlink' ? linkText(args[0]) : map(args[0], ON_ENTRY.has(base));
      if (args.length > 1 && TWO_PATHS.has(base)) args[1] = map(args[1], ON_ENTRY.has(base));
      return Reflect.apply(fn, this, args);
    };
    wrappers.set(fn, wrapped); // a promisified form refers to itself
    // realpath.native and the promisified form of exists take a path too.
    for (const key of Reflect.ownKeys(fn)) {
      if (key === 'prototype') continue;
      const property = Object.getOwnPropertyDescriptor(fn, key);
      if (typeof property.value === 'function') property.value = wrap(property.value, name);
      Object.defineProperty(wrapped, key, property);
    }
    return wrapped;
  };
  for (const api of [fs, fs.promises]) {
    for (const name of Object.keys(api)) {
      // Capitalised names are classes; ReadStream and WriteStream open
      // through fs.open.
      if (/^[A-Z_]/.test(name) || typeof api[name] !== 'function') continue;
      api[name] = wrap(api[name], name);
    }
  }

  const read = (file) => fs.readFileSync(file, 'utf8');
  const memory = (key) => {
    const found = new RegExp('^' + key + ':\\s+(\\d+) kB$', 'm').exec(read('/proc/meminfo'));
    return found ? Number(found[1]) * 1024 : 0;
  };
  os.totalmem = () => memory('MemTotal');
  // libuv takes MemAvailable, and the kernel's free memory when that is 0.
  os.freemem = () => memory('MemAvailable') || memory('MemFree');
  os.loadavg = () => read('/proc/loadavg').split(' ').slice(0, 3).map(Number);
  os.uptime = () => Number(read('/proc/uptime').split(' ')[0]);
  os.cpus = () => (read('/proc/stat').match(/^cpu\d+ .*$/gm) || []).map((line) => {
    const [user, nice, sys, idle, , irq] = line.split(/\s+/).slice(1).map(Number);
    return { model: 'synthetic', speed: 0, times: { user, nice, sys, idle, irq } };
  });
  // import { readFileSync } from 'node:fs' sees the replacements as well.
  require('node:module').syncBuiltinESMExports();
}

module.exports = { DEFAULT_HOST, checkScenario, seedHost, writeHost, readHost, confine, isolate, isolateOracle };
