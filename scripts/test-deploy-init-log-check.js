'use strict';
// Behavioral proof for deploy.sh's judgement of a Node-RED start
// (check_node_red_start, used by the deploy's own health check and by the
// owed check of a retry).
//
// /gui answers as soon as Node-RED's HTTP listener binds, before the flows
// run, and the boot node can refuse its devices-CHECK rebuild and carry on
// (it logs "devices rebuild ABORTED"). So the check waits for the boot
// node's completion line as well as /gui (PR #242).
//
// The start's log lines are the lines after a marker the deploy writes with
// logger just before the start. logread's ring is 128 KiB and evicts, so a
// line count taken before the start can point past it, and the completion
// line of a healthy start can be missed. Not seen is not failed: only an
// observed failure (an error line of the start, the service not running,
// /gui not answering) fails the start. A healthy start whose completion line
// cannot be seen is "unverified"; it keeps running.
//
// The test runs deploy.sh's own shell text (between its markers) with a real
// POSIX shell. logger and logread are stubs over one log file; logread can
// return the whole log, nothing, the log with the start scrolled out, or the
// last lines of a full ring, be absent, or hang. The gateways have no
// timeout(1), so deploy.sh limits logread and ubus itself; every run checks
// that no process outlives it, the limit's own sleep included.
//
// OSI_TEST_SH runs deploy.sh's text under another shell, for example a
// gateway's own ash: "qemu-arm-static -L <root> <root>/bin/busybox ash".
const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');
const { spawnSync } = require('node:child_process');

const REPO = path.resolve(__dirname, '..');
const DEPLOY = fs.readFileSync(path.join(REPO, 'deploy.sh'), 'utf8');

function fragment(name) {
  const begin = new RegExp(`^[ \\t]*# ${name} begin[ \\t]*$`, 'm').exec(DEPLOY);
  const end = new RegExp(`^[ \\t]*# ${name} end[ \\t]*$`, 'm').exec(DEPLOY);
  assert.ok(begin && end && end.index > begin.index, `deploy.sh is missing the "# ${name} begin/end" markers`);
  return DEPLOY.slice(DEPLOY.indexOf('\n', begin.index) + 1, end.index);
}

const SHELL = (process.env.OSI_TEST_SH || '/bin/sh').split(' ');

function hostTool(name) {
  return [path.dirname(process.execPath), '/usr/bin', '/bin'].map((d) => path.join(d, name)).find((f) => fs.existsSync(f));
}

const made = [];
process.on('exit', () => { for (const dir of made) fs.rmSync(dir, { recursive: true, force: true }); });

// logread modes: whole | empty | rotated (the start scrolled out: only lines
// written after the start's last line) | ring (the last 3 lines) | absent |
// late (the completion line, or the failure line, shows only once /gui was
// asked) | hang-first | hang-always | hang-after-output.
//
// A short sleep returns at once. The limits' sleeps last their real time, or
// `limitSeconds` in the runs that reach one.
function stubs(dir, logreadMode, limitSeconds) {
  const bin = path.join(dir, 'bin');
  fs.mkdirSync(bin);
  const write = (name, body) => fs.writeFileSync(path.join(bin, name), `#!/bin/sh\n${body}\n`, { mode: 0o755 });
  const hang = `exec ${hostTool('sleep')} 600`;
  write('sleep', `case "$1" in 10|40) exec ${hostTool('sleep')} ${limitSeconds || '"$1"'} ;; esac`);
  write('ubus', `if [ "$NODE_STATE" = hung-second ] && ! grep -q ubus "$CALLS"; then
  echo ubus >> "$CALLS"
  echo '{}'
  exit 0
fi
echo ubus >> "$CALLS"\n${hang}`);
  write('logger', 'shift 2; printf "Nov 12 12:00:00 gw osi-deploy: %s\\n" "$*" >> "$LOG"');
  write('wget', 'echo wget >> "$CALLS"; exit "${GUI_RC:-0}"');
  const reads = {
    whole: 'cat "$LOG"',
    empty: 'exit 0',
    rotated: 'printf "%s\\n" "Nov 12 12:05:00 gw kernel: later line"',
    ring: 'tail -n 3 "$LOG"',
    // The device case (third fixture, ring full of short lines): the lines
    // leaving the ring are longer than those entering it, so the line count
    // FALLS across the restart; the start's lines are all still there.
    shrunk: 'awk -v n="$BEFORE_LINES" \'NR > n\' "$LOG"',
    late: 'if grep -q wget "$CALLS"; then cat "$LOG"; else head -n 2 "$LOG"; fi',
    'hang-first': `[ "$(grep -c logread "$CALLS")" != 1 ] || ${hang}\ncat "$LOG"`,
    'hang-always': hang,
    'hang-after-output': `cat "$LOG"\n${hang}`,
  };
  if (logreadMode !== 'absent') write('logread', `echo logread >> "$CALLS"\n${reads[logreadMode]}`);
  // Only the shell's own needs beside the stubs: no system logread or logger.
  for (const tool of ['cat', 'tail', 'awk', 'grep', 'head', 'printf', 'node']) {
    const found = hostTool(tool);
    if (found && !fs.existsSync(path.join(bin, tool))) fs.symlinkSync(found, path.join(bin, tool));
  }
  return bin;
}

// The start's own lines, written to the log after the marker.
function startLines({ complete = true, failure = null, flood = 0, lateFailure = null }) {
  const lines = ['node-red[42]: Welcome to Node-RED'];
  for (let i = 0; i < flood; i += 1) lines.push(`node-red[42]: [info] flood line ${i}`);
  if (failure) lines.push(`node-red[42]: ${failure}`);
  if (complete) lines.push('node-red[42]: sync-init: schema init complete');
  if (lateFailure) lines.push(`node-red[42]: ${lateFailure}`);
  lines.push('node-red[42]: [info] Started flows');
  return lines.map((l) => `Nov 12 12:00:01 gw ${l}`).join('\n') + '\n';
}

// The processes of a run: those that carry its log path in their environment.
function processesOf(log) {
  return fs.readdirSync('/proc').filter((pid) => /^\d+$/.test(pid)).filter((pid) => {
    try {
      return fs.readFileSync(`/proc/${pid}/environ`, 'latin1').split('\0').includes(`LOG=${log}`);
    } catch (_) {
      return false; // gone, or another user's
    }
  });
}

// Runs the marker, the simulated start and the check. state: running |
// stopped | unreadable | hung (deploy.sh's own state query, on a ubus that
// never returns). waits: the check's two arguments. Returns { verdict,
// reason, probe, calls, stdout, stderr }.
function judge({ logread = 'whole', start = {}, state = 'running', gui = 0, before = '', block = 'check', waits = '6 2', limitSeconds }) {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'osi-start-check-'));
  made.push(dir);
  const log = path.join(dir, 'log');
  fs.writeFileSync(log, before);
  const startFile = path.join(dir, 'start');
  fs.writeFileSync(startFile, startLines(start));
  const run = block === 'check'
    ? `check_node_red_start ${waits}\n` + 'printf "VERDICT=%s\\nREASON=%s\\n" "$NODE_RED_START_VERDICT" "$NODE_RED_START_REASON"'
    : `PROBE_OK=1\n${fragment('init log check')}\nprintf "VERDICT=%s\\nPROBE_OK=%s\\n" "$NODE_RED_START_VERDICT" "$PROBE_OK"`;
  const script = `set -eu
DEPLOY_STAMP=new
NODE_RED_LOG_MARK=""
${state.startsWith('hung') ? fragment('node-red service state') : `node_red_service_state() {
  case "$NODE_STATE" in unreadable) return 1 ;; *) printf '%s\\n' "$NODE_STATE" ;; esac
}`}
${fragment('node-red health wait')}
${fragment('node-red start check')}
mark_node_red_log
cat "$START" >> "$LOG"
${run}
`;
  const callsFile = path.join(dir, 'calls');
  fs.writeFileSync(callsFile, '');
  // Files, not pipes: a process left behind would hold a pipe open, and the
  // test would wait for it instead of reporting it.
  const out = ['stdout', 'stderr'].map((name) => path.join(dir, name));
  const fds = out.map((file) => fs.openSync(file, 'w'));
  const result = spawnSync(SHELL[0], [...SHELL.slice(1), '-c', script], {
    stdio: ['ignore', ...fds],
    timeout: 15000,
    killSignal: 'SIGKILL',
    env: { PATH: stubs(dir, logread, limitSeconds), LOG: log, CALLS: callsFile, START: startFile, BEFORE_LINES: String(before.split('\n').filter(Boolean).length), NODE_STATE: state, GUI_RC: String(gui), NODE_RED_INIT_TIMEOUT: '6', NODE_RED_HEALTH_TIMEOUT: '2' },
  });
  fds.forEach((fd) => fs.closeSync(fd));
  [result.stdout, result.stderr] = out.map((file) => fs.readFileSync(file, 'utf8'));
  let left = processesOf(log);
  // A process just killed may take a moment to go.
  for (let i = 0; left.length && i < 10; i += 1) {
    spawnSync(hostTool('sleep'), ['0.02']);
    left = processesOf(log);
  }
  const leftNames = left.map((pid) => {
    try { return fs.readFileSync(`/proc/${pid}/cmdline`, 'utf8').replaceAll('\0', ' ').trim(); } catch (_) { return pid; }
  });
  for (const pid of left) try { process.kill(Number(pid), 'SIGKILL'); } catch (_) { /* gone */ }
  assert.equal(result.error, undefined, `the check did not end: ${result.error}`);
  assert.equal(result.status, 0, `stdout=${result.stdout}\nstderr=${result.stderr}`);
  assert.deepEqual(leftNames, [], 'the check left processes behind');
  const calls = (name) => fs.readFileSync(callsFile, 'utf8').split('\n').filter((l) => l === name).length;
  const get = (key) => ((new RegExp(`^${key}=(.*)$`, 'm').exec(result.stdout) || [])[1] || '').trim();
  return { verdict: get('VERDICT'), reason: get('REASON'), probe: get('PROBE_OK'), calls, stdout: result.stdout, stderr: result.stderr };
}

test('a healthy start with its completion line after the marker is healthy', () => {
  const r = judge({});
  assert.equal(r.verdict, 'healthy', r.reason);
});

test('an abort from an earlier boot, before the marker, does not count', () => {
  const r = judge({ before: 'Nov 12 11:00:00 gw node-red[7]: devices rebuild ABORTED (devices left intact): old\n' });
  assert.equal(r.verdict, 'healthy', r.reason);
});

// The four logs of the ruling, each on a healthy start: none fails.
for (const [name, logread, start] of [
  ['an empty log', 'empty', {}],
  ['a rotated log with the start scrolled out', 'rotated', {}],
  ['a full ring that evicted the marker', 'ring', { flood: 40 }],
  ['no logread', 'absent', {}],
]) {
  test(`a healthy start with ${name} is unverified, never failed`, () => {
    const r = judge({ logread, start });
    assert.equal(r.verdict, 'unverified', r.reason);
    assert.match(r.reason, /no failure was observed/);
  });
}

// Before this change the check counted lines by position and failed closed
// on "not seen"; the ring case is the one Fable's blocker named.
test('a healthy start on a full ring is not judged by line position', () => {
  const r = judge({ logread: 'ring', start: { flood: 40 }, before: 'x\n'.repeat(200) });
  assert.notEqual(r.verdict, 'failed', r.reason);
});

// NEW-30, as measured on a device: a full ring whose line count falls from
// 3,262 to 2,963 across the restart. A position taken before the restart
// points past the end; the marker still finds the completion line.
test('a healthy start on a ring whose line count falls across the restart is healthy', () => {
  const before = Array.from({ length: 60 }, (_, i) => `Nov 12 11:59:00 gw kernel: a longer line from before the deploy, number ${i}`).join('\n') + '\n';
  const r = judge({ logread: 'shrunk', before });
  assert.equal(r.verdict, 'healthy', r.reason);
});

test('no position in the log ring is read anywhere in deploy.sh', () => {
  assert.doesNotMatch(DEPLOY, /logread[^\n]*\|\s*wc -l/);
  assert.doesNotMatch(DEPLOY, /tail -n "\+\$\(\(/);
});

// Observed failures: each of them fails the start.
for (const line of [
  'devices rebuild ABORTED (devices left intact): boom',
  '[red] Uncaught Exception:',
  '[error] Failed to start server:',
  '[warn] Error loading flows: Error: bad',
]) {
  test(`the start logging "${line}" fails it`, () => {
    const r = judge({ start: { failure: line, complete: false } });
    assert.equal(r.verdict, 'failed');
    assert.match(r.reason, /the start logged/);
  });
}

test('a failure line after the completion line still fails the start', () => {
  const r = judge({ start: { lateFailure: '[red] Uncaught Exception:' } });
  assert.equal(r.verdict, 'failed', r.reason);
});

test('the service not running fails the start, whatever the log shows', () => {
  for (const logread of ['whole', 'empty', 'absent']) {
    const r = judge({ logread, state: 'stopped', gui: 1 });
    assert.equal(r.verdict, 'failed', `${logread}: ${r.reason}`);
    assert.match(r.reason, /not running/);
  }
});

test('/gui not answering with the service running fails the start', () => {
  const r = judge({ gui: 1 });
  assert.equal(r.verdict, 'failed');
  assert.match(r.reason, /\/gui did not answer/);
});

test('an unreadable service state is not a failure: /gui decides', () => {
  assert.equal(judge({ state: 'unreadable' }).verdict, 'unverified');
  assert.equal(judge({ state: 'unreadable', gui: 1 }).verdict, 'failed');
});

// A completion line that comes after the wait for it, while /gui is asked, is
// still seen before the verdict; so is a failure line.
test('a completion line logged after its wait ended makes the start healthy', () => {
  const r = judge({ logread: 'late' });
  assert.equal(r.verdict, 'healthy', r.reason);
  assert.equal(judge({ logread: 'late', state: 'unreadable' }).verdict, 'unverified');
  assert.equal(judge({ logread: 'late', start: { failure: '[red] Uncaught Exception:' } }).verdict, 'failed');
});

// Calls that never return (a deploy stood still in one for 25 minutes). The
// waits are the shipped 45 and 30 seconds; a call that was cut counts with
// its full limit.
test('a logread that hangs once is cut and asked again', () => {
  const r = judge({ logread: 'hang-first', waits: '45 30', limitSeconds: 2 });
  assert.equal(r.verdict, 'healthy', r.reason);
  assert.match(r.reason, /after 12s/);
});

test('a logread that always hangs leaves the start unverified, within the wait', () => {
  const r = judge({ logread: 'hang-always', waits: '45 30', limitSeconds: 0.3 });
  assert.equal(r.verdict, 'unverified', r.reason);
  assert.match(r.reason, /logread did not finish within 10s.*no failure was observed/);
  assert.equal(r.calls('logread'), 5, 'four in the wait (12s each) and the last look');
  assert.equal(judge({ logread: 'hang-always', waits: '45 30', limitSeconds: 0.3, gui: 1 }).verdict, 'failed');
});

test('what logread printed before it hung still counts', () => {
  const opts = { logread: 'hang-after-output', waits: '45 30', limitSeconds: 2 };
  assert.equal(judge(opts).verdict, 'healthy');
  assert.equal(judge({ ...opts, start: { failure: '[red] Uncaught Exception:' } }).verdict, 'failed');
});

test('a ubus that hangs is not a failure: /gui decides, and the time counts', () => {
  const opts = { state: 'hung', limitSeconds: 2 };
  const up = judge({ ...opts, waits: '45 30' });
  assert.equal(up.verdict, 'unverified', up.reason);
  assert.match(up.reason, /service state could not be read/);
  assert.equal(up.calls('ubus'), 1);
  const silent = judge({ ...opts, waits: '45 30', gui: 1 });
  assert.equal(silent.verdict, 'failed', silent.reason);
  assert.equal(silent.calls('wget'), 1, '/gui is always asked once');
  assert.equal(judge({ ...opts, waits: '45 45', gui: 1 }).calls('wget'), 5, 'five of the 45 seconds are left');
});

test('a later hung service query leaves only the remaining GUI wait', () => {
  const r = judge({ state: 'hung-second', limitSeconds: 1, waits: '45 45', gui: 1 });
  assert.equal(r.verdict, 'failed', r.reason);
  assert.equal(r.calls('ubus'), 2);
  assert.equal(r.calls('wget'), 4, '45 seconds less one prior poll and the 40 second limit');
});

test('the deploy maps the verdicts: healthy commits, unverified keeps running, failed rolls back', () => {
  assert.equal(judge({ block: 'deploy' }).probe, '0');
  assert.equal(judge({ block: 'deploy', logread: 'absent' }).probe, 'unverified');
  assert.equal(judge({ block: 'deploy', gui: 1 }).probe, '1');
});
