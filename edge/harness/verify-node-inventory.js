#!/usr/bin/env node
'use strict';
// Offline inventory check (plan v2 item 1): every HTTP route, enabled inject
// and MQTT node of the pinned Node-RED flows.json needs a production Go
// counterpart, except the gaps listed in edge/harness/node-inventory-gaps.json;
// the #790 routes stay unreachable; the list's findings still hold.
//
//   node edge/harness/verify-node-inventory.js --go-root <dir> [--release] [--json]
//   node edge/harness/verify-node-inventory.js --go-ref <rev> [--flows <file>] [--node-ref <40-hex>] [--release] [--json]
//
// --go-root   read <dir>/edge/go, e.g. a sealed archive extraction (no git needed)
// --go-ref    or read edge/go from this commit with git (the working tree is not read)
// --flows     the pinned Node-RED flows.json (default: the bcm2712 profile copy in
//             this tree, pins.node.path)
// --node-ref  the commit it came from (default: edge/reference.pin). It must equal
//             pins.node.commit and edge/reference.pin, and the file must hash to
//             pins.node.sha256 and pins.node.blob. There is no fallback.
// --gaps      the known-gaps list (default edge/harness/node-inventory-gaps.json)
// --timers    logical timer names (default edge/harness/timers.json)
// --release   permit named holds only and require zero deferred cloud commands
//
// Exit 0: the observed gaps are exactly the listed ones (release: and all are
// holds). Exit 1: ratchet, hold or finding failure. Exit 2: bad input, pin
// mismatch or a Go registration the resolver cannot read.
const fs = require('node:fs'), path = require('node:path');
const { execFileSync } = require('node:child_process');
const inv = require('./lib/node-inventory');

const ROOT = path.resolve(__dirname, '../..');
const DEFAULT_GAPS = path.join(__dirname, 'node-inventory-gaps.json');
const DEFAULT_TIMERS = path.join(__dirname, 'timers.json');
const REFERENCE_PIN = path.join(ROOT, 'edge/reference.pin');

function parseArgs(argv) {
  const out = { release: false, json: false };
  const VALUE = ['--flows', '--node-ref', '--go-ref', '--go-root', '--gaps', '--timers'];
  for (let i = 0; i < argv.length; i++) {
    const a = argv[i];
    if (a === '--release') out.release = true;
    else if (a === '--json') out.json = true;
    else if (VALUE.includes(a)) {
      if (i + 1 >= argv.length) throw new Error(`${a} needs a value`);
      out[a.slice(2).replace(/-(\w)/g, (_, c) => c.toUpperCase())] = argv[++i];
    } else throw new Error(`unknown argument ${a}`);
  }
  if (Boolean(out.goRef) === Boolean(out.goRoot)) throw new Error('give exactly one of --go-ref and --go-root');
  return out;
}

// Non-test Go files under edge/go of a commit, read from the object store.
function goFilesFromGit(rev, cwd = ROOT) {
  const commit = execFileSync('git', ['rev-parse', '--verify', `${rev}^{commit}`], { cwd, encoding: 'utf8' }).trim();
  const ls = execFileSync('git', ['ls-tree', '-r', '-z', commit, '--', 'edge/go'], { cwd, encoding: 'utf8', maxBuffer: 64 << 20 });
  const entries = ls.split('\0').filter(Boolean).map((l) => {
    const [meta, file] = l.split('\t');
    const [, type, oid] = meta.split(' ');
    return { file, type, oid };
  }).filter((e) => e.type === 'blob' && e.file.endsWith('.go') && !e.file.endsWith('_test.go'));
  const buf = execFileSync('git', ['cat-file', '--batch'], { cwd, input: entries.map((e) => e.oid).join('\n') + '\n', maxBuffer: 512 << 20 });
  const files = [];
  let at = 0;
  for (const e of entries) {
    const nl = buf.indexOf(0x0a, at);
    const header = buf.slice(at, nl).toString('utf8').split(' ');
    if (header[0] !== e.oid || header[1] !== 'blob') throw new Error(`git cat-file: unexpected header ${header.join(' ')} for ${e.file}`);
    const size = Number(header[2]);
    files.push({ file: e.file, text: buf.slice(nl + 1, nl + 1 + size).toString('utf8') });
    at = nl + 1 + size + 1;
  }
  return { label: `commit ${commit}`, commit, files };
}

function goFilesFromDir(root) {
  const base = path.join(root, 'edge/go');
  if (!fs.existsSync(base)) throw new Error(`${base} does not exist`);
  const files = [];
  (function walk(d) {
    for (const e of fs.readdirSync(path.join(root, d), { withFileTypes: true })) {
      const p = path.posix.join(d, e.name);
      if (e.isDirectory()) walk(p);
      else if (p.endsWith('.go') && !p.endsWith('_test.go')) files.push({ file: p, text: fs.readFileSync(path.join(root, p), 'utf8') });
    }
  })('edge/go');
  return { label: `directory ${path.resolve(root)}`, commit: null, files: files.sort((a, b) => (a.file < b.file ? -1 : 1)) };
}

function countLines(node, observed, gapsDoc, timersMap, goTimers) {
  const c = node.counts, d = node.disabled;
  const n = (list, s) => list.filter((x) => x.status === s).length;
  const of = (family) => observed.filter((x) => x.family === family);
  const h = of('http'), t = of('timer'), inj = of('inject'), mi = of('mqtt-in');
  const out = observed.filter((x) => x.family === 'mqtt');
  const list = (a) => (a.length ? ` (${a.join(', ')})` : '');
  const plan = gapsDoc.plan || {};
  const harness = Object.keys(timersMap).filter((k) => !k.startsWith('_'));
  const target = (k) => timersMap[k]['node-red'];
  const goStock = new Set(goTimers.filter((x) => x.tier === 'stock').map((x) => x.name));
  const goTest = new Set(goTimers.filter((x) => x.tier === 'test').map((x) => x.name));
  const live = new Set(t.map((x) => x.key));
  const consumers = new Set(mi.map((x) => x.nodes[0]));
  const lines = [
    `http    ${c.httpNodes} http-in nodes, ${c.httpPairs} method/path pairs, ${c.httpNonOptions} without OPTIONS; ${c.httpNodes - c.httpLive} in disabled tabs or nodes${list(d.http)}; ${c.httpLive} enabled = ${c.httpLiveNonOptions} + ${c.httpLiveOptions} OPTIONS: ${n(h, 'covered')} covered, ${n(h, 'test-only')} test-only, ${n(h, 'absent')} no Go route`,
    `inject  ${c.injectNodes} inject nodes; ${c.injectNodes - c.injectLive} disabled${list(d.inject)}; ${c.injectLive} enabled = ${c.injectRecurring} recurring + ${c.injectOnce} once + ${c.injectManual} manual; recurring: ${n(t, 'covered')} covered, ${n(t, 'test-only')} test-only, ${n(t, 'absent')} no Go timer; once and manual: ${inj.length} effect(s), ${n(inj, 'covered')} covered, ${n(inj, 'absent')} absent, ${n(inj, 'untraced')} untraced`,
    `mqtt    in ${c.mqttIn} nodes, ${c.mqttIn - c.mqttInLive} disabled${list(d.mqttIn)}, ${c.mqttInLive} consumers traced one by one: ${consumers.size} with ${mi.length} effect(s), ${n(mi, 'covered')} covered, ${n(mi, 'absent')} absent, ${n(mi, 'untraced')} untraced; out ${c.mqttOut} nodes, ${c.mqttOut - c.mqttOutLive} disabled${list(d.mqttOut)}, ${c.mqttOutLive} live: ${n(out, 'dynamic')} with the topic set at run time, ${n(out, 'covered')} covered, ${n(out, 'absent')} no Go publisher`,
  ];
  if (plan.httpRoutes != null) lines.push(`plan    "about ${plan.httpRoutes}" routes = ${c.httpNonOptions} http-in without OPTIONS, of which ${c.httpLiveNonOptions} enabled (${c.httpNonOptions - c.httpLiveNonOptions} in a disabled tab); with the ${c.httpLiveOptions} OPTIONS nodes ${c.httpLive} enabled`);
  if (plan.recurringInjects != null) lines.push(`plan    ${plan.recurringInjects} recurring injects in the plan, ${c.injectRecurring} at the pin; timers.json has ${harness.length}: ${harness.filter((k) => goStock.has(k)).length} production Go, ${harness.filter((k) => !goStock.has(k) && goTest.has(k)).length} test build only, ${harness.filter((k) => !goStock.has(k) && !goTest.has(k)).length} none; ${[...live].filter((id) => !harness.some((k) => target(k) === id)).length} of ${live.size} recurring injects are not in timers.json`);
  if (gapsDoc.removed) lines.push(`holds   ${gapsDoc.removed.pairs.length} method/path pairs removed by ${gapsDoc.removed.commit.slice(0, 8)} (${gapsDoc.removed.hold}) checked unreachable in the pinned flows and in every Go build`);
  if (gapsDoc.findings) lines.push(`finding ${gapsDoc.findings.length} finding(s): ${gapsDoc.findings.map((f) => f.id).join(', ')}`);
  return lines;
}

// Like the gap list, these rows belong to the checker alongside the candidate.
function deferredFailures(rows, release) {
  if (!Array.isArray(rows)) throw new Error('dispatch inventory needs deferredCommands');
  const seen = new Set(), failures = [];
  for (const row of rows) {
    if (!row || !['commandType', 'source', 'owner', 'interim'].every((k) => typeof row[k] === 'string' && row[k].trim()) ||
        !/^[A-Z][A-Z0-9_]*$/.test(row.commandType) || !/^de8abaa0:.+:[1-9]\d*$/.test(row.source)) {
      throw new Error('invalid deferred command in dispatch inventory');
    }
    if (seen.has(row.commandType)) throw new Error('duplicate deferred command ' + row.commandType);
    seen.add(row.commandType);
    if (release) failures.push(`release: deferred command ${row.commandType} (${row.owner})`);
  }
  return failures;
}

function main(argv) {
  let args;
  try { args = parseArgs(argv); } catch (e) { console.error(`verify-node-inventory: ${e.message}`); return 2; }
  let gapsDoc, timersMap, referencePin = null;
  try {
    gapsDoc = JSON.parse(fs.readFileSync(args.gaps || DEFAULT_GAPS, 'utf8'));
    timersMap = JSON.parse(fs.readFileSync(args.timers || DEFAULT_TIMERS, 'utf8'));
    referencePin = fs.readFileSync(REFERENCE_PIN, 'utf8').trim();
  } catch (e) { console.error(`verify-node-inventory: ${e.message}`); return 2; }
  const pin = (gapsDoc.pins && gapsDoc.pins.node) || {};
  const flowsPath = args.flows || path.join(ROOT, pin.path || '');
  const nodeRef = args.nodeRef || referencePin;
  let flowsBuf = null;
  try { flowsBuf = fs.readFileSync(flowsPath); } catch (e) { console.error(`verify-node-inventory: cannot read flows ${flowsPath}: ${e.message}`); }
  const pinFailures = inv.checkPins(gapsDoc, { flowsBuf, nodeRef, referencePin });
  if (pinFailures.length) {
    for (const f of pinFailures) console.error(`PIN  ${f}`);
    console.error('verify-node-inventory: the packet is not the pinned Node-RED reference; nothing compared');
    return 2;
  }
  let node;
  try { node = inv.extractNode(JSON.parse(flowsBuf.toString('utf8'))); } catch (e) { console.error(`verify-node-inventory: flows ${flowsPath}: ${e.message}`); return 2; }
  let go;
  try { go = args.goRef ? goFilesFromGit(args.goRef) : goFilesFromDir(args.goRoot); } catch (e) { console.error(`verify-node-inventory: Go tree: ${e.message}`); return 2; }
  let goInv, observed, goOnly, gaps, failures;
  try {
    const dispatch = JSON.parse(fs.readFileSync(path.join(ROOT, 'edge/contracts/dispatch-inventory.json'), 'utf8'));
    goInv = inv.extractGo(go.files);
    ({ observed, goOnly, gaps, failures } = inv.evaluate(node, goInv, gapsDoc, timersMap, { release: args.release }));
    failures.push(...deferredFailures(dispatch.deferredCommands, args.release));
  } catch (e) { console.error(`verify-node-inventory: cannot evaluate the inputs: ${e.message}`); return 2; }

  if (args.json) {
    process.stdout.write(JSON.stringify({ node: { ref: nodeRef, counts: node.counts, disabled: node.disabled }, go: { source: go.label, problems: goInv.problems, subscribe: goInv.subscribe, publish: goInv.publish, tables: goInv.tables }, observed, goOnly, failures, mode: args.release ? 'release' : 'default' }, null, 2) + '\n');
  } else {
    console.log(`node-inventory: Node-RED ${pin.commit} ${pin.path} (sha256 ${pin.sha256.slice(0, 12)}) vs Go ${go.label}; known-gaps list v${gapsDoc.version}${gapsDoc.pins.go && gapsDoc.pins.go.commit !== go.commit ? ` (measured on ${gapsDoc.pins.go.commit})` : ''}`);
    for (const l of countLines(node, observed, gapsDoc, timersMap, goInv.timers)) console.log('  ' + l);
    if (goOnly.length) { console.log(`Go registrations with no live Node-RED counterpart (report only): ${goOnly.length}`); for (const g of goOnly) console.log('  ' + g); }
    if (goInv.publish.length) console.log(`Go static publish topics (report only): ${goInv.publish.join(', ')}`);
    const known = new Map((gapsDoc.gaps || []).map((g) => [g.id, g]));
    console.log(`gaps: ${gaps.length}`);
    for (const o of gaps) {
      const k = known.get(o.id);
      console.log(`  ${(k ? k.category + (k.hold ? ' ' + k.hold : '') : 'UNLISTED').padEnd(17)} ${o.id}  [${o.status}] ${o.source} (${o.tab})`);
    }
  }
  for (const p of goInv.problems) console.error(`GO   ${p}`);
  for (const f of failures) console.error(`FAIL ${f}`);
  if (goInv.problems.length) { console.error('verify-node-inventory: Go registrations that do not resolve; the result is incomplete'); return 2; }
  if (!args.json) console.log(`${failures.length ? 'FAIL' : 'PASS'} (${args.release ? 'release' : 'default'} mode): ${gaps.length} gap(s), ${failures.length} failure(s)`);
  return failures.length ? 1 : 0;
}

if (require.main === module) process.exitCode = main(process.argv.slice(2));

module.exports = { main, deferredFailures, parseArgs, goFilesFromGit, goFilesFromDir, countLines };
