#!/usr/bin/env node
'use strict';
// Boots one synthetic database twice (A and B) under the real Node-RED oracle,
// through parity.js's oracleBoot, and prints one JSON line for the Go parity
// test (edge/go/internal/farmboot/boot_oracle_test.go). The two boots measure
// what the boot node itself leaves nondeterministic. Workstation and builder
// only; synthetic databases only. Node-RED and the node's flows run unchanged.
//
//   OSI_ORACLE_NODE=<pinned node> node edge/boot/oracle-bridge.js /abs/input.db /abs/out-dir
const path = require('node:path');
const { oracleBoot, pinnedNode } = require('./parity');

async function main([input, out]) {
  if (!input || !out || !path.isAbsolute(input) || !path.isAbsolute(out)) throw new Error('usage: oracle-bridge.js /abs/input.db /abs/out-dir');
  const node = pinnedNode();
  const runs = [];
  for (const name of ['A', 'B']) {
    const started = Date.now();
    const r = await oracleBoot(node, input, path.join(out, name));
    const metadata = r.info.metadata || {};
    runs.push({
      name, db: r.db, startedMs: started, finishedMs: Date.now(),
      node: r.info.nodeVersion, sqlite: r.info.sqliteVersion, nodeRed: metadata.nodeRed,
      sqliteAddon: metadata.packages && metadata.packages.sqlite3, nativePaths: metadata.nativePaths || [],
      syncInit: r.syncInit.map((l) => ({ level: l.level, msg: String(l.msg).slice(0, 500) })),
      other: r.otherLogs.map((l) => ({ level: l.level, msg: `${l.type}:${l.id} ${l.msg}`.slice(0, 300) })),
    });
  }
  process.stdout.write(JSON.stringify({ runs }) + '\n');
}

main(process.argv.slice(2)).catch((e) => {
  process.stderr.write('oracle-bridge: ' + ((e && e.message) || e) + '\n');
  process.exitCode = 1;
});
