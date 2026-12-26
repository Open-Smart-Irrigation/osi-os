'use strict';
// edge/package/test/split-go-tests.js, which `go test -exec` starts in place of
// a test program. Go takes its verdict from the exit status, so every fault
// must end in a status other than 0. A script stands in for the program.
const test = require('node:test'), assert = require('node:assert');
const { spawn } = require('node:child_process');
const fs = require('node:fs'), os = require('node:os'), path = require('node:path');

const SPLIT = path.join(__dirname, '../../package/test/split-go-tests.js');
const ALL = ['TestA', 'TestB', 'TestC', 'TestD', 'TestE', 'TestF', 'TestG'];
// Waits end after 10 s or a little more. $$ stays the process id that the script started.
const PROGRAM = `#!/usr/bin/env bash
cd "$(dirname "$0")"
await() { for n in {1..200}; do [ "$(ls -d $1 2> /dev/null | wc -l)" -ge "$2" ] && return; sleep 0.05; done; echo "no $1"; exit 3; }
hang() { trap "$1" QUIT; touch hangs; for n in {1..200}; do sleep 0.05; done; echo woke up; }
case "$*" in *'-test.list .'*)
  [ "$MODE" != stuck ] || hang 'echo stack trace; exit 0'
  [ "$MODE" = nolist ] || printf '%s\\n' ${ALL.join(' ')} BenchmarkA
  [ "$MODE" != list ]; exit ;; esac
run=; while [ $# -gt 0 ]; do case "$1" in -test.run) run=$2; shift ;; -test.run=*) run=\${1#*=} ;; esac; shift; done
touch "started-$$"
[ "$MODE" != slow ] || sleep 2
[ "$MODE" != good ] || await 'started-*' "$PROCESSES"
rc=0
for t in ${ALL.join(' ')}; do
  [[ -z "$run" || "$t" =~ $run ]] || continue
  [ "$MODE" != leak ] || [ "$t" != TestA ] || sleep 4.5
  if [ "$t" = TestB ]; then case "$MODE" in
    fail) echo "--- FAIL: $t (0.00s)"; rc=1; continue ;;
    quits) exit 0 ;;
    crash) echo 'panic: boom' >&2; exit 2 ;;
    killed) printf unfinished; kill -9 $$ ;;
    twice) echo "--- PASS: $t (0.00s)" ;;
    unlisted) echo "--- PASS: TestX (0.00s)" ;;
    leak) sleep 8.5 & ;;
    lag) sleep 6.5 & ;;
    hang) await A-ended 1; hang 'echo stack trace; exit 2' ;;
    deaf) await A-ended 1; hang '' ;;
  esac; fi
  echo "--- PASS: $t (0.00s)"
  [ "$t" != TestA ] || touch A-ended
done
if [ "$MODE" = late ] && [[ TestB =~ $run ]]; then echo PASS; exit 2; fi
[ "$rc" = 0 ] && echo PASS || echo FAIL
exit "$rc"
`;

async function split(t, mode, { program = 'osi-edge.test', more = [], processes = 3, limit = '0m50s', out: sink = 'pipe' } = {}) {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'osi-split-go-tests-'));
  t.after(() => fs.rmSync(dir, { recursive: true, force: true }));
  fs.writeFileSync(path.join(dir, program), PROGRAM, { mode: 0o755 });
  const child = spawn(process.execPath, [SPLIT, path.join(dir, program), '-test.paniconexit0', `-test.timeout=${limit}`, '-test.v=true', ...more],
    { env: { ...process.env, MODE: mode, PROCESSES: processes }, stdio: ['ignore', sink, 'inherit'] });
  let out = '', status;
  child.stdout?.on('data', (d) => { out += d; });
  const closed = new Promise((resolve) => { child.on('close', (code) => { status = code; resolve(); }); });
  if (['hang', 'deaf', 'stuck'].includes(mode)) {
    while (status === undefined && !fs.existsSync(path.join(dir, 'hangs'))) await new Promise((resolve) => { setTimeout(resolve, 20); });
    child.kill('SIGQUIT');
  }
  await closed;
  return { status, out, passed: [...out.matchAll(/^--- PASS: (\w+) /gm)].map((m) => m[1]) };
}

test.describe('split-go-tests', { concurrency: 4 }, () => {
  test('three processes at the same time run every test once', async (t) => {
    const r = await split(t, 'good');
    assert.strictEqual(r.status, 0, r.out);
    assert.deepStrictEqual([...r.passed].sort(), ALL);
    assert.strictEqual(r.out.match(/^PASS$/gm).length, 3);
  });

  for (const [mode, ...says] of [
    ['fail', /^--- FAIL: TestB /m, /ended with status 1/], ['late', /ended with status 2/], ['quits', /did not end: TestB TestE;/],
    ['crash', /^panic: boom$/m, /ended with status 2/], ['killed', /^unfinished\n/m, /ended with SIGKILL/],
    ['twice', /ended twice or were not listed: TestB\n/], ['unlisted', /ended twice or were not listed: TestX\n/],
    ['leak', /^--- PASS: TestB /m, /a test left a process running/], // gone 4 s after the last process ended, 8.5 s after its own
    ['list', /^TestA$/m, /no list of tests/], ['nolist', /no list of tests/],
    ['hang', /^stack trace$/m, /^--- PASS: TestA /m], ['stuck', /^stack trace$/m, /^split-go-tests: no list of tests\n(?![^]*tests in)/m],
    ['deaf', /^--- PASS: TestA /m, /ended with SIGKILL\n(?![^]*woke up)/],
  ]) {
    test(`a fault ends in status 1, and the output says why: ${mode}`, async (t) => {
      const r = await split(t, mode);
      assert.strictEqual(r.status, 1, r.out);
      for (const line of says) assert.match(r.out, line);
    });
  }

  test('a left process may stay for a tenth of the time limit', async (t) => {
    const r = await split(t, 'lag', { limit: '1m20s' });
    assert.strictEqual(r.status, 0, r.out);
  });

  test('three processes that together outlive the time limit are a failure', async (t) => {
    const r = await split(t, 'slow', { limit: '0m5s' });
    assert.strictEqual(r.status, 1);
    assert.match(r.out, /together took \d+ s, longer than the time limit/);
  });

  test('output that cannot be written is a failure', async (t) => {
    assert.strictEqual((await split(t, 'good', { out: fs.openSync('/dev/full', 'w') })).status, 1);
  });

  test('another program and a run with -run start as they are', async (t) => {
    const other = await split(t, 'good', { program: 'auth.test', processes: 1 });
    assert.deepStrictEqual([other.status, other.passed, other.out.match(/^PASS$/gm).length], [0, ALL, 1]);
    const one = await split(t, 'good', { more: ['-test.run=^TestC$'], processes: 1 });
    assert.deepStrictEqual([one.status, one.passed], [0, ['TestC']]);
    assert.strictEqual((await split(t, 'crash', { program: 'auth.test' })).status, 2);
  });
});
