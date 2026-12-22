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
// Every look first reads the persistent log the gateway keeps (UCI
// system.@system[0].log_file, and the older half that logread renamed to
// <file>.old). While that shows the marker of this start, logread is not
// asked, except once before the verdict when the completion line is missing.
// A readable file without the marker gets 20 s to catch up; after that,
// logread is asked at most every 30 s, and once before the verdict. The uci
// stub names the file; a run without one behaves as a gateway that keeps no
// such log, and there logread is asked at every look.
//
// OSI_TEST_SH runs deploy.sh's text under another shell, for example a
// gateway's own ash: "qemu-arm-static -L <root> <root>/bin/busybox ash".
// OSI_TEST_AWK does the same for awk (give absolute paths).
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
function stubs(dir, logreadMode, limitSeconds, hangs) {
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
  // Lines in $LATE reach the persistent log only once /gui was asked, those in
  // $LATE_RING the ring.
  write('wget', 'echo wget >> "$CALLS"; [ ! -s "$LATE_RING" ] || { cat "$LATE_RING" >> "$LOG"; : > "$LATE_RING"; }; [ ! -s "$LATE" ] || { cat "$LATE" >> "$SYSLOG"; : > "$LATE"; }; exit "${GUI_RC:-0}"');
  write('uci', `echo "uci $*" >> "$CALLS"
[ "$(grep -c '^uci' "$CALLS")" != "$DELAY" ] || cat "$LOG" > "$SYSLOG"
[ "$*" = "-q get system.@system[0].log_file" ] || exit 1
${hangs === 'uci' ? hang : '[ -n "$LOG_FILE" ] || exit 1\necho "$LOG_FILE"'}`);
  const awk = process.env.OSI_TEST_AWK || hostTool('awk');
  write('awk', `case "$*" in *"$SYSLOG") echo awk-file >> "$CALLS"; ${hangs === 'awk' ? hang : ''} ;; esac\nexec ${awk} "$@"`);
  const reads = {
    whole: 'cat "$LOG"',
    empty: 'exit 0',
    failed: 'exit 1',
    // logd restarted after the marker: only what came later is in the ring.
    restarted: 'awk \'/schema init complete/ { seen = 1 } seen\' "$LOG"',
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
// reason, probe, calls, ringLooks, stdout, stderr }. ringLooks: the looks (1,
// 2, ...) that asked logread. A look asks uci once, and without scanSeconds or
// a cut call look n of the wait comes after 2 * (n - 1) seconds.
//
// persist: shell text that writes the persistent log $SYSLOG after the start;
// PERSIST copies the whole log. Without it no log file is configured. late:
// lines added to it once /gui was asked; '@marker' stands
// for the marker and the line after it. lateRing: the same for the ring. delay: the look (1, 2, ...) at which
// it catches up with the whole log. hangs: uci, or awk on that file.
const PERSIST = 'cat "$LOG" > "$SYSLOG"';
function judge({ logread = 'whole', start = {}, state = 'running', gui = 0, before = '', block = 'check', waits = '6 2', limitSeconds, persist = '', late = '', lateRing = '', delay = 0, hangs, scanSeconds = 0 }) {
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
# Sleep is stubbed. Advance a fake monotonic clock on each log scan.
nrs_fake=0
node_red_uptime() {
  nrs_now=$(( $nrs_fake + ${scanSeconds} ))
  nrs_fake=$nrs_now
}
mark_node_red_log
cat "$START" >> "$LOG"
${persist}
[ "$(cat "$LATE")" != @marker ] || head -n 2 "$LOG" > "$LATE"
${run}
`;
  const syslog = path.join(dir, 'osi-system.log');
  const lateFile = path.join(dir, 'late');
  fs.writeFileSync(lateFile, late);
  const lateRingFile = path.join(dir, 'late-ring');
  fs.writeFileSync(lateRingFile, lateRing);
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
    env: { PATH: stubs(dir, logread, limitSeconds, hangs), LOG: log, SYSLOG: syslog, LOG_FILE: persist ? syslog : '', LATE: lateFile, LATE_RING: lateRingFile, DELAY: String(delay), CALLS: callsFile, START: startFile, BEFORE_LINES: String(before.split('\n').filter(Boolean).length), NODE_STATE: state, GUI_RC: String(gui), NODE_RED_INIT_TIMEOUT: '6', NODE_RED_HEALTH_TIMEOUT: '2' },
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
  const calls = (name) => fs.readFileSync(callsFile, 'utf8').split('\n').filter((l) => l.split(' ')[0] === name).length;
  let look = 0;
  const ringLooks = [];
  for (const line of fs.readFileSync(callsFile, 'utf8').split('\n')) {
    if (line.startsWith('uci ')) look += 1;
    if (line === 'logread') ringLooks.push(look);
  }
  const get = (key) => ((new RegExp(`^${key}=(.*)$`, 'm').exec(result.stdout) || [])[1] || '').trim();
  return { verdict: get('VERDICT'), reason: get('REASON'), probe: get('PROBE_OK'), calls, ringLooks, stdout: result.stdout, stderr: result.stderr };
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

// The persistent log is read first. An upgrade whose marker and completion line
// were both in it was reported unverified, because logread no longer showed the
// marker.
const LINE = (text) => `Nov 12 12:00:02 gw node-red[42]: ${text}\n`;
const COMPLETE = 'sync-init: schema init complete';
const FAILURE = '[red] Uncaught Exception:';
const STALE = ': > "$SYSLOG"'; // readable, without this start's marker
const FROZEN = 'head -n 2 "$LOG" > "$SYSLOG"'; // the marker and one line after it
for (const [name, logread] of [
  ['works', 'whole'],
  ['would hang', 'hang-always'],
  ['prints nothing', 'empty'],
  ['fails', 'failed'],
  ['is absent', 'absent'],
  ['has lost the marker', 'rotated'],
  ['lost the marker when logd restarted before the completion line', 'restarted'],
]) {
  test(`when logread ${name}, the persistent log judges the start and logread is not asked`, () => {
    const ok = judge({ logread, persist: PERSIST });
    assert.equal(ok.verdict, 'healthy', ok.reason);
    assert.match(ok.reason, /complete' after 0s in \/.*osi-system\.log; the service is running/);
    assert.equal(ok.calls('logread'), 0);
    assert.equal(ok.calls('awk-file'), 2, 'one look in the wait and the last look');
    for (const start of [{ failure: '[red] Uncaught Exception:', complete: false }, { failure: '[red] Uncaught Exception:' }, { lateFailure: '[red] Uncaught Exception:' }]) {
      const bad = judge({ logread, start, persist: PERSIST });
      assert.equal(bad.verdict, 'failed', bad.reason);
      assert.match(bad.reason, /the start logged: .*Uncaught Exception:/);
      assert.equal(bad.calls('logread'), 0);
    }
  });
}

test('a persistent log frozen after the marker: logread is asked once, before the verdict', () => {
  const ok = judge({ persist: FROZEN, waits: '45 30' });
  assert.equal(ok.verdict, 'healthy', ok.reason);
  assert.match(ok.reason, /complete' after its 45s wait; the service is running/);
  assert.deepEqual(ok.ringLooks, [24], '23 looks in the wait, then the last look');
  const bad = judge({ persist: FROZEN, start: { failure: FAILURE } });
  assert.equal(bad.verdict, 'failed', bad.reason);
  assert.equal(bad.calls('logread'), 1);
});

test('a last logread that settles nothing leaves what the persistent log showed', () => {
  for (const logread of ['whole', 'empty', 'failed', 'rotated', 'absent', 'hang-always']) {
    const r = judge({ logread, limitSeconds: 0.3, persist: FROZEN, start: { complete: false } });
    assert.equal(r.verdict, 'unverified', `${logread}: ${r.reason}`);
    assert.match(r.reason, /^the completion line was not seen within 6s in \/.*osi-system\.log; \/gui answers and no failure was observed$/, logread);
    assert.equal(r.calls('logread'), logread === 'absent' ? 0 : 1);
    const gui = judge({ logread, limitSeconds: 0.3, persist: FROZEN, start: { complete: false }, gui: 1 });
    assert.equal(gui.verdict, 'failed', `${logread}: ${gui.reason}`);
  }
});

test('a readable persistent log without the marker: logread after 20s, then every 30s, then once at the end', () => {
  for (const persist of [STALE, `printf '%s' '${LINE('an older line')}' > "$SYSLOG"`]) {
    const opts = { persist, start: { complete: false } };
    assert.deepEqual(judge({ ...opts, waits: '90 2' }).ringLooks, [11, 26, 41, 46], 'after 20, 50 and 80 s, and the last look');
    assert.deepEqual(judge({ ...opts, waits: '45 30' }).ringLooks, [11, 24], 'the shipped waits');
    const short = judge(opts);
    assert.deepEqual(short.ringLooks, [4], 'a wait shorter than 20 s');
    assert.equal(short.verdict, 'unverified', short.reason);
    assert.equal(short.calls('awk-file'), 4, 'the file is read at every look');
  }
});

test('a persistent log that never shows the marker: logread judges the start', () => {
  const opts = { persist: STALE, waits: '45 30' };
  const ok = judge(opts);
  assert.equal(ok.verdict, 'healthy', ok.reason);
  assert.match(ok.reason, /complete' after 20s; the service is running/);
  assert.deepEqual(ok.ringLooks, [11, 12], 'the look that saw it and the last look');
  const bad = judge({ ...opts, start: { failure: FAILURE } });
  assert.equal(bad.verdict, 'failed', bad.reason);
  assert.deepEqual(bad.ringLooks, [11]);
  const blind = judge({ ...opts, logread: 'empty' });
  assert.equal(blind.verdict, 'unverified', blind.reason);
  assert.match(blind.reason, /marker is not in the log \(evicted or not logged\), nor in \/.*osi-system\.log, so/);
});

test('successful scans count toward the 20s and the 30s', () => {
  const r = judge({ persist: STALE, waits: '45 30', scanSeconds: 7, start: { complete: false } });
  assert.deepEqual(r.ringLooks, [4, 8], 'looks start after 0, 7, 14, 21, 28, 35 and 42 s');
  assert.equal(r.calls('uci'), 8);
});

test('a hanging logread behind a stale persistent log is cut, counted and not asked again at once', () => {
  const opts = { logread: 'hang-always', limitSeconds: 0.3, persist: STALE, waits: '45 30' };
  const r = judge(opts);
  assert.equal(r.verdict, 'unverified', r.reason);
  assert.match(r.reason, /logread did not finish within 10s, nor in \/.*osi-system\.log/);
  assert.deepEqual(r.ringLooks, [11, 19], '20 s, 10 s in the cut call, seven more looks, the last look');
  const late = judge({ ...opts, delay: 12 });
  assert.equal(late.verdict, 'healthy', late.reason);
  assert.match(late.reason, /after 32s in \//);
  assert.deepEqual(late.ringLooks, [11]);
});

test('a missing or unreadable persistent log: logread is asked at every look', () => {
  const unreadable = ['node -e "require(\'fs\').mkdirSync(process.env.SYSLOG)"'];
  // Permissions do not stop root.
  if (process.getuid() !== 0) unreadable.push(`${PERSIST}; node -e "require('fs').chmodSync(process.env.SYSLOG, 0)"`);
  for (const persist of ['', ':', ...unreadable]) {
    const ok = judge({ persist });
    assert.equal(ok.verdict, 'healthy', ok.reason);
    assert.match(ok.reason, /complete' after 0s; the service is running/);
    assert.deepEqual(ok.ringLooks, [1, 2]);
    assert.deepEqual(judge({ persist, start: { complete: false } }).ringLooks, [1, 2, 3, 4]);
    assert.deepEqual(judge({ persist, start: { failure: FAILURE } }).ringLooks, [1]);
  }
});

test('the persistent log is read across a rotation, the older half first', () => {
  const split = (first) => `awk '/osi-deploy/ { exit } { print }' "$LOG" > "$SYSLOG.old"; ${first}`;
  const markerInOld = split(`awk '/${COMPLETE}/ { exit } { print }' "$LOG" > "$SYSLOG.old"; awk '/${COMPLETE}/ { on = 1 } on' "$LOG" > "$SYSLOG"`);
  assert.equal(judge({ logread: 'empty', persist: markerInOld }).verdict, 'healthy');
  assert.equal(judge({ logread: 'empty', persist: markerInOld, start: { lateFailure: '[red] Uncaught Exception:' } }).verdict, 'failed');
  assert.equal(judge({ logread: 'empty', persist: markerInOld, start: { failure: '[red] Uncaught Exception:' } }).verdict, 'failed');
  const allInOld = 'cat "$LOG" > "$SYSLOG.old"; : > "$SYSLOG"';
  assert.equal(judge({ logread: 'empty', persist: allInOld }).verdict, 'healthy');
  const oldOnly = judge({ persist: markerInOld });
  assert.match(oldOnly.reason, /after 0s in/);
  assert.equal(oldOnly.calls('logread'), 0, 'the marker in the older half counts');
  const allInNew = split('awk \'/osi-deploy/ { on = 1 } on\' "$LOG" > "$SYSLOG"');
  assert.equal(judge({ logread: 'empty', persist: allInNew, before: LINE('devices rebuild ABORTED: old') }).verdict, 'healthy');
});

test('between logread renaming the log and opening its replacement, only .old exists', () => {
  // ubox 85f10530 log/logread.c renames to "%s.old" before open(O_CREAT).
  const persist = 'cat "$LOG" > "$SYSLOG.old"';
  const ok = judge({ persist });
  assert.equal(ok.verdict, 'healthy', ok.reason);
  assert.match(ok.reason, /in \/.*osi-system\.log\.old;/);
  assert.equal(ok.calls('logread'), 0);
  assert.equal(judge({ logread: 'empty', persist, start: { complete: false } }).verdict, 'unverified');
  assert.equal(judge({ logread: 'empty', persist, start: { failure: 'Error loading flows:' } }).verdict, 'failed');
});

test('successful scans count toward the wait and reported completion time', () => {
  const opts = { logread: 'empty', persist: PERSIST, scanSeconds: 7, waits: '6 2' };
  const slow = judge({ ...opts, start: { complete: false } });
  assert.equal(slow.calls('awk-file'), 2, 'one long scan and the final look');
  assert.deepEqual(slow.ringLooks, [2]);
  assert.equal(slow.verdict, 'unverified');
  assert.match(judge(opts).reason, /after 7s in/);
});

test('an unreadable current log withdraws a completion, never a failure', () => {
  const unreadable = 'cat "$LOG" > "$SYSLOG.old"; node -e "require(\'fs\').mkdirSync(process.env.SYSLOG)"';
  const r = judge({ logread: 'empty', persist: unreadable });
  assert.equal(r.verdict, 'unverified', r.reason);
  assert.match(r.reason, /could not read .*osi-system.log to the end/);
  assert.doesNotMatch(r.reason, /completion line was not seen/);
  assert.equal(judge({ logread: 'empty', persist: unreadable, start: { failure: '[red] Uncaught Exception:' } }).verdict, 'failed');
  assert.equal(judge({ logread: 'empty', persist: ':' }).verdict, 'unverified', 'no such file');
  // logread can still show the whole start; short of that, the read error stays
  // the reason.
  const ring = judge({ persist: unreadable });
  assert.equal(ring.verdict, 'healthy', ring.reason);
  assert.deepEqual(ring.ringLooks, [1, 2]);
  const open = judge({ persist: unreadable, start: { complete: false } });
  assert.match(open.reason, /could not read .*osi-system.log to the end/);
});

test('an earlier deploy in the persistent log proves nothing about this start', () => {
  const old = `Nov 12 11:00:00 gw osi-deploy: osi-deploy: Node-RED start old.1.1 follows\n${LINE(COMPLETE)}`;
  for (const persist of ['cat "$OLD" > "$SYSLOG"', 'cat "$OLD" > "$SYSLOG.old"; cat "$START" > "$SYSLOG"']) {
    const r = judge({ logread: 'empty', persist: persist.replace('cat "$OLD"', `printf '%s' '${old}'`) });
    assert.equal(r.verdict, 'unverified', r.reason);
    assert.match(r.reason, /marker is not in the log \(evicted or not logged\), nor in \/.*osi-system\.log, so the completion line could not be seen/);
  }
  // The same lines before this start's marker do not hide it either.
  assert.equal(judge({ logread: 'empty', persist: PERSIST, before: old, start: { complete: false } }).verdict, 'unverified');
});

test('no persistent log configured: the verdict and its reason are those of logread alone', () => {
  const tail = '; /gui answers and no failure was observed';
  const reasons = {
    empty: "the start's marker is not in the log (evicted or not logged), so the completion line could not be seen",
    absent: 'logread is unavailable, so the completion line could not be seen',
    whole: 'the completion line was not seen within 6s',
  };
  for (const [logread, reason] of Object.entries(reasons)) {
    const r = judge({ logread, start: { complete: false } });
    assert.equal(r.verdict, 'unverified');
    assert.equal(r.reason, reason + tail);
    assert.equal(r.calls('awk-file'), 0);
  }
});

test('the persistent log stays the source while it shows the marker', () => {
  const bad = judge({ persist: `${PERSIST}; printf '%s' '${LINE(FAILURE)}' >> "$SYSLOG"` });
  assert.equal(bad.verdict, 'failed', bad.reason);
  assert.equal(bad.calls('logread'), 0);
  // The known limit of that: when the file stops right after the completion
  // line, a failure that only the ring holds is not seen.
  const frozen = judge({ persist: `${PERSIST}; printf '%s' '${LINE(FAILURE)}' >> "$LOG"` });
  assert.equal(frozen.verdict, 'healthy', frozen.reason);
  assert.equal(frozen.calls('logread'), 0);
});

test('a failure logread printed before it was cut stands', () => {
  for (const persist of ['', ':', STALE]) {
    const cut = judge({ logread: 'hang-after-output', limitSeconds: 0.3, persist, start: { failure: FAILURE } });
    assert.equal(cut.verdict, 'failed', cut.reason);
    assert.equal(cut.calls('logread'), 1);
  }
});

test('a failure logged after completion, before the verdict, fails the start in either log', () => {
  const inFile = judge({ persist: PERSIST, late: LINE(FAILURE) });
  assert.equal(inFile.verdict, 'failed', inFile.reason);
  assert.equal(inFile.calls('logread'), 0);
  const inRing = judge({ persist: STALE, waits: '45 30', lateRing: LINE(FAILURE) });
  assert.equal(inRing.verdict, 'failed', inRing.reason);
  assert.deepEqual(inRing.ringLooks, [11, 12]);
  assert.equal(judge({ lateRing: LINE(FAILURE) }).verdict, 'failed', 'no persistent log');
  // The file catches up to the marker alone after logread showed completion.
  const half = judge({ persist: STALE, waits: '45 30', late: '@marker', lateRing: LINE(FAILURE) });
  assert.equal(half.verdict, 'failed', half.reason);
});

test('the last look reads the persistent log too, and its reason comes from that look', () => {
  const start = { complete: false };
  const opts = { logread: 'empty', persist: PERSIST, start };
  const late = judge({ ...opts, late: LINE(COMPLETE) });
  assert.equal(late.verdict, 'healthy', late.reason);
  assert.match(late.reason, /after its 6s wait in \/.*osi-system\.log/);
  assert.equal(late.calls('logread'), 0);
  assert.equal(judge({ ...opts, start: {}, late: LINE('[red] Uncaught Exception:') }).verdict, 'failed');
  const none = judge(opts);
  assert.equal(none.verdict, 'unverified');
  assert.match(none.reason, /the completion line was not seen within 6s in \/.*osi-system\.log; \/gui answers/);
  assert.equal(none.calls('awk-file'), 4, 'three in the wait and the last look; none for the reason');
  assert.deepEqual(none.ringLooks, [4]);
});

// The process that writes the persistent log can lag behind the start.
test('a persistent log that catches up during the wait is read afresh', () => {
  for (const persist of [STALE, FROZEN]) {
    const r = judge({ logread: 'empty', persist, delay: 3 });
    assert.equal(r.verdict, 'healthy', r.reason);
    assert.match(r.reason, /after 4s in/);
    const slow = judge({ persist, delay: 10, waits: '45 30' });
    assert.match(slow.reason, /after 18s in/);
    assert.equal(r.calls('logread') + slow.calls('logread'), 0);
    assert.equal(judge({ logread: 'empty', persist, delay: 3, start: { failure: '[red] Uncaught Exception:' } }).verdict, 'failed');
  }
});

test('a hung uci or a hung read of the persistent log is cut, and its time counts', () => {
  for (const [hangs, reason] of [
    ['uci', /nor could the log file setting be read within 10s/],
    ['awk', /nor could \/.*osi-system\.log be read within 10s/],
  ]) {
    const r = judge({ logread: 'empty', waits: '45 30', limitSeconds: 0.3, persist: PERSIST, hangs });
    assert.equal(r.verdict, 'unverified', r.reason);
    assert.match(r.reason, reason);
    assert.equal(r.calls('uci'), 5, `${hangs}: four in the wait (12s each) and the last look`);
    assert.deepEqual(r.ringLooks, [1, 2, 3, 4, 5], hangs);
    const ring = judge({ waits: '45 30', limitSeconds: 0.3, persist: PERSIST, hangs });
    assert.equal(ring.verdict, 'healthy', ring.reason);
    assert.match(ring.reason, /complete' after 10s; the service is running/);
  }
});

test('two full halves of the persistent log are read, and the reported line is short', () => {
  // 2 MiB each, the size at which logread rotates.
  const flood = (file) => `awk 'BEGIN { for (i = 0; i < 21000; i++) printf "Nov 12 12:00:01 gw node-red[42]: [info] %060d\\n", i }' ${file}`;
  const persist = `cat "$LOG" > "$SYSLOG.old"; ${flood('>> "$SYSLOG.old"')}; ${flood('> "$SYSLOG"')}`;
  assert.equal(judge({ logread: 'empty', persist }).verdict, 'healthy');
  const r = judge({ logread: 'empty', persist, start: { failure: `[red] Uncaught Exception: ${'x'.repeat(5000)}` } });
  assert.equal(r.verdict, 'failed');
  assert.ok(r.reason.length < 600, `${r.reason.length} characters`);
});

test('the deploy maps the verdicts: healthy commits, unverified keeps running, failed rolls back', () => {
  assert.equal(judge({ block: 'deploy' }).probe, '0');
  assert.equal(judge({ block: 'deploy', logread: 'absent' }).probe, 'unverified');
  assert.equal(judge({ block: 'deploy', gui: 1 }).probe, '1');
});
