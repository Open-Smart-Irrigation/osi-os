'use strict';
const { spawn } = require('node:child_process');
const { createInterface } = require('node:readline');
const path = require('node:path');
const { farm } = require('./farm');

function watch() {
  const bin = path.join(
    process.env.B || path.join(require('node:os').homedir(), '.cache/osi-twatch'),
    'client',
  );
  const proc = spawn(bin, [], { stdio: ['pipe', 'pipe', 'inherit'] });
  const lines = createInterface({ input: proc.stdout })[Symbol.asyncIterator]();
  async function action(input = '') {
    proc.stdin.write((Buffer.isBuffer(input) ? input.toString('hex') : input) + '\n');
    const { value, done } = await lines.next();
    if (done) throw Error('watch exited');
    const [ok, hex, ...fields] = value.split('|');
    const text = fields.pop().replaceAll('~', '\n');
    return { ok: ok === 'ok', bytes: Buffer.from(hex, 'hex'), keys: fields, text };
  }
  return { action, close: () => proc.stdin.end() };
}

async function main() {
  const f = await farm(10);
  const serial = process.argv.includes('--serial');
  const w = serial ? null : watch();
  const show = (s) =>
    console.log(
      '\n' +
        s.text +
        '\n\n' +
        s.keys
          .map((v, i) => v && i + ' ' + v)
          .filter(Boolean)
          .join('   '),
    );
  const input = createInterface({ input: process.stdin });
  try {
    if (w) show(await w.action());
    for await (const line of input) {
      if (serial) {
        if (/^OSI (?:[0-9a-f]{8}|01[0-9a-f]{10}|[0-9a-f]{32})$/.test(line)) {
          console.log((await f.exchange(Buffer.from(line.slice(4), 'hex'))).toString('hex'));
        }
        continue;
      }
      if (line === 'q') break;
      if (!/^[0-3]$/.test(line)) continue;
      let screen = await w.action(line);
      if (screen.bytes.length) {
        const reply = await f.exchange(screen.bytes);
        console.log('↑ ' + screen.bytes.length + ' B   ↓ ' + reply.length + ' B');
        screen = await w.action(reply);
      }
      show(screen);
    }
  } finally {
    w?.close();
    f.cleanup();
  }
}
module.exports = { watch };
if (require.main === module)
  main().catch((e) => {
    console.error(e);
    process.exitCode = 1;
  });
