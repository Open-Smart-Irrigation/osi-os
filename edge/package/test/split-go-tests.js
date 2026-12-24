'use strict';
// For `go test -exec`: Go starts every test program through this script, and
// still builds it, limits its time and writes the closing ok or FAIL line.
// cmd/osi-edge takes nine tenths of the time and runs its tests one after
// another, so its program runs three times at once, each with every third test.
// Any other program, or a run with -run, starts as it is.
const { spawn } = require('node:child_process');
const { basename } = require('node:path');

const [program, ...flags] = process.argv.slice(2);
if (basename(program) !== 'osi-edge.test' || flags.some((f) => f.startsWith('-test.run='))) {
  const child = spawn(program, flags, { stdio: 'inherit' });
  process.on('SIGQUIT', () => child.kill('SIGQUIT'));
  child.on('exit', (code, signal) => {
    if (signal) console.error(`split-go-tests: the program ended with ${signal}`);
    process.exit(code ?? 1);
  });
} else split();

async function split() {
  // Like Go: after its program ended, a process that a test left running may
  // hold the output open for a tenth of the time limit, at least 5 s.
  const [, h, m, s] = /^-test\.timeout=(?:(\d+)h)?(?:(\d+)m)?(?:([\d.]+)s)?$/m.exec(flags.join('\n')) || [];
  const limit = ((h || 0) * 3600 + (m || 0) * 60 + Number(s || 0)) * 1000, grace = Math.max(5000, limit / 10);
  const running = new Set(), output = [];
  let failed = false, spent = 0;
  const fail = (why) => { failed = true; output.push(`split-go-tests: ${why}\n`); };

  // Runs the program and returns what it wrote. sh joins stderr to stdout.
  const run = (more, env) => new Promise((resolve) => {
    const child = spawn('/bin/sh', ['-c', 'exec "$0" "$@" 2>&1', program, ...flags, ...more], { env, stdio: ['ignore', 'pipe', 'inherit'] });
    const chunks = [], start = performance.now();
    let timer;
    running.add(child);
    child.stdout.on('data', (chunk) => chunks.push(chunk));
    child.on('exit', (code, signal) => {
      spent += performance.now() - start;
      if (code !== 0) fail(`the program ended with ${signal || `status ${code}`}`);
      timer = setTimeout(() => { fail('a test left a process running'); child.stdout.destroy(); }, grace);
    });
    child.on('close', () => { clearTimeout(timer); running.delete(child); resolve(Buffer.concat(chunks)); });
  });

  // When its own limit is over, Go fails the package, sends SIGQUIT for the
  // stack traces, and sends SIGKILL one grace period later.
  process.on('SIGQUIT', () => {
    failed = true; // start nothing more
    for (const child of running) child.kill('SIGQUIT');
    setTimeout(() => { for (const child of running) child.kill('SIGKILL'); }, grace * 0.8).unref();
    setTimeout(() => { for (const child of running) child.stdout.destroy(); }, grace * 0.9).unref();
  });

  const listed = await run(['-test.list', '.'], process.env);
  const tests = listed.toString().split('\n').filter((name) => name && !name.startsWith('Benchmark'));
  if (failed || !tests.length) { fail('no list of tests'); output.push(listed); }
  else {
    const env = { ...process.env, GOMEMLIMIT: '1GiB' }; // each; one process had 3GiB
    const parts = await Promise.all([0, 1, 2].map((i) => run(['-test.run', `^(${tests.filter((_, n) => n % 3 === i).join('|')})$`], env)));
    for (const part of parts) output.push(part, part.at(-1) === 10 ? '' : '\n');
    // Every listed test must have ended exactly once, whichever process had it.
    const ended = parts.flatMap((part) => [...part.toString().matchAll(/^--- (?:PASS|FAIL|SKIP): (\S+) \(/gm)].map((r) => r[1])).sort();
    const never = tests.filter((name) => !ended.includes(name)), extra = ended.filter((name, n) => name === ended[n - 1] || !tests.includes(name));
    if (never.length || extra.length) fail(`tests that did not end: ${never.join(' ') || 'none'}; that ended twice or were not listed: ${extra.join(' ') || 'none'}`);
    // The limit is for the whole package, however many processes share it.
    if (limit && spent > limit) fail(`the processes together took ${Math.round(spent / 1000)} s, longer than the time limit`);
    output.push(`split-go-tests: ${ended.length} tests in ${parts.length} processes\n`);
  }
  process.stdout.write(Buffer.concat(output.map((o) => Buffer.from(o))), (error) => process.exit(failed || error ? 1 : 0));
}
