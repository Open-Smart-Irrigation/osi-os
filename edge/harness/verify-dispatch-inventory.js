#!/usr/bin/env node
'use strict';
// Verifier for the dispatch-boundary contract between the Node-RED backend and
// the Go port: edge/contracts/dispatch-inventory.json.
//
//   node edge/harness/verify-dispatch-inventory.js             per-row summary; exit 1 on any failure
//   node edge/harness/verify-dispatch-inventory.js --markdown  print edge/contracts/DISPATCH-INVENTORY.md
//   node edge/harness/verify-dispatch-inventory.js --write-markdown
//   node edge/harness/verify-dispatch-inventory.js --fix-lines rewrite line numbers of anchors that moved
//   node edge/harness/verify-dispatch-inventory.js --scan      entry points and the effects they reach
//   node edge/harness/verify-dispatch-inventory.js --require-pass suite.log[,init.log]
//                                                  also require a sealed PASS for every Go and shell probe
//
// A failure is any of: a check with go null, no probe or status "open"; a
// file, line or excerpt that does not resolve; a probe that does not resolve
// to exactly one scenario step, Go test or shell test line; a Go entry point
// that reaches an effect sink with no inventory entry for that effect; an
// inventory entry the scan cannot match.
//
// Probe kinds:
//   edge/harness/scenarios/<file>.json#<step>  scenario step, run on Node-RED and Go (parity)
//   go:<package dir>#<Test>[/<subtest>]        Go test in that package (Go only)
//   sh:<script>#<line>                         shell test whose output ends with that line (Go only)
const fs = require('node:fs'), path = require('node:path');
const { scan, SINK_EFFECTS } = require('./lib/dispatch-scan');

const ROOT = path.resolve(__dirname, '../..');
const INVENTORY = 'edge/contracts/dispatch-inventory.json';
const MARKDOWN = 'edge/contracts/DISPATCH-INVENTORY.md';
const SCHEMA = 'database/seed-blank.sql';
const KINDS = ['http', 'timer', 'uplink', 'startup', 'shared'];

function repoIO(root = ROOT) {
  return {
    read: (p) => fs.readFileSync(path.join(root, p), 'utf8'),
    exists: (p) => fs.existsSync(path.join(root, p)) && fs.statSync(path.join(root, p)).isFile(),
    list: (d) => {
      const dir = path.join(root, d);
      if (!fs.existsSync(dir) || !fs.statSync(dir).isDirectory()) return null;
      return fs.readdirSync(dir, { withFileTypes: true }).filter((e) => e.isFile()).map((e) => e.name).sort();
    },
    goFiles: () => {
      const out = [];
      (function walk(d) {
        for (const e of fs.readdirSync(path.join(root, d), { withFileTypes: true })) {
          const p = path.posix.join(d, e.name);
          if (e.isDirectory()) walk(p);
          else if (p.endsWith('.go') && !p.endsWith('_test.go')) out.push(p);
        }
      })('edge/go');
      return out.sort();
    },
  };
}

// "path:12" or "path:12-15".
function parseRef(ref) {
  const m = /^([^:#\s]+):(\d+)(?:-(\d+))?$/.exec(ref || '');
  if (!m) return null;
  const start = Number(m[2]), end = m[3] ? Number(m[3]) : start;
  return { file: m[1], start, end: Math.max(start, end) };
}

function makeLines(io) {
  const cache = new Map();
  return (file) => {
    if (!cache.has(file)) cache.set(file, io.exists(file) ? io.read(file).split('\n') : null);
    return cache.get(file);
  };
}

// Resolve one reference and its excerpt. Returns {ok, problem, movedTo}.
function checkRef(lines, ref, excerpt, label) {
  if (ref == null) return { ok: false, problem: `${label} is null` };
  const r = parseRef(ref);
  if (!r) return { ok: false, problem: `${label} "${ref}" is not path:line or path:start-end` };
  const ls = lines(r.file);
  if (!ls) return { ok: false, problem: `${label} file ${r.file} does not exist` };
  if (r.end > ls.length) return { ok: false, problem: `${label} ${ref}: file has only ${ls.length} lines` };
  if (!excerpt) return { ok: false, problem: `${label} ${ref} has no excerpt to re-find it by` };
  // Search the whole text, so an excerpt may span lines (joined by "\n").
  const text = ls.join('\n');
  const hits = [];
  for (let at = text.indexOf(excerpt); at !== -1; at = text.indexOf(excerpt, at + 1)) hits.push(text.slice(0, at).split('\n').length);
  if (!hits.length) return { ok: false, problem: `${label} ${ref}: excerpt ${JSON.stringify(excerpt)} not found in ${r.file}` };
  if (hits.length > 1) return { ok: false, problem: `${label} ${ref}: excerpt ${JSON.stringify(excerpt)} occurs ${hits.length} times in ${r.file} (lines ${hits.slice(0, 5).join(', ')}); make it unique` };
  const at = hits[0];
  if (at !== r.start) {
    if (at > r.start && at <= r.end) return { ok: false, problem: `${label} ${ref}: excerpt is on line ${at}; it must be on the first line of the range`, movedTo: at };
    return { ok: false, problem: `${label} ${ref}: excerpt is now at line ${at} (run --fix-lines)`, movedTo: at };
  }
  return { ok: true };
}

// A probe reference: {kind: 'scenario'|'go'|'sh', ...} or null.
function parseProbe(probe) {
  if (typeof probe !== 'string') return null;
  let m;
  if ((m = /^(edge\/harness\/scenarios\/[^#]+\.json)#(.+)$/.exec(probe))) return { kind: 'scenario', file: m[1], step: m[2] };
  if ((m = /^go:(edge\/go(?:\/[\w.-]+)*)#(Test\w*)(?:\/([^\s/]+))?$/.exec(probe))) return { kind: 'go', dir: m[1], test: m[2], sub: m[3] || null };
  if ((m = /^sh:([^#\s]+\.sh)#(\S.*)$/.exec(probe))) return { kind: 'sh', file: m[1], line: m[2] };
  return null;
}

// The import path of a package directory under edge/go, from edge/go/go.mod.
function goImportPath(io, dir) {
  const mod = io.exists('edge/go/go.mod') ? (/^module\s+(\S+)/m.exec(io.read('edge/go/go.mod')) || [])[1] : null;
  if (!mod) return null;
  return dir === 'edge/go' ? mod : mod + dir.slice('edge/go'.length);
}

// Build constraints the stock test run satisfies: none, or linux alone.
const STOCK_TEST_CONSTRAINT = /^(linux)?$/;

// Resolve a Go probe to one test function (and one t.Run literal for a
// subtest) in a test file of the stock run. Returns a problem or null.
function checkGoProbe(io, p) {
  const files = io.list(p.dir);
  if (!files) return `probe package ${p.dir} does not exist`;
  const decl = new RegExp('^func ' + p.test + '\\(t \\*testing\\.T\\) \\{$', 'gm');
  const hits = [];
  for (const f of files.filter((n) => n.endsWith('_test.go'))) {
    const file = `${p.dir}/${f}`, text = io.read(file);
    for (let m = decl.exec(text); m; m = decl.exec(text)) hits.push({ file, text, at: m.index });
  }
  if (!hits.length) return `Go test ${p.test} not found in ${p.dir}`;
  if (hits.length > 1) return `Go test ${p.test} is defined ${hits.length} times in ${p.dir} (${hits.map((h) => h.file).join(', ')})`;
  const [{ file, text, at }] = hits;
  const constraint = (/^\/\/go:build\s+(.*)$/m.exec(text.slice(0, text.indexOf('\npackage ') + 1)) || [])[1];
  if (constraint != null && !STOCK_TEST_CONSTRAINT.test(constraint.trim())) return `Go test ${p.test} is in ${file}, behind build constraint "${constraint.trim()}", outside the stock test run`;
  if (!p.sub) return null;
  const end = text.indexOf('\n}\n', at);
  const body = text.slice(at, end === -1 ? text.length : end);
  const runs = [...body.matchAll(/\bt\.Run\(\s*"((?:[^"\\\n]|\\.)*)"/g)].filter((m) => m[1].replace(/ /g, '_') === p.sub);
  if (!runs.length) return `subtest "${p.sub}" is not a t.Run literal in ${p.test} (${file})`;
  if (runs.length > 1) return `subtest "${p.sub}" occurs ${runs.length} times in ${p.test} (${file})`;
  return null;
}

function checkProbe(io, probe) {
  if (probe == null) return 'probe is null';
  const p = parseProbe(probe);
  if (!p) return `probe "${probe}" is not edge/harness/scenarios/<file>.json#<step-id>, go:<package dir>#<Test>[/<subtest>] or sh:<script>#<line>`;
  if (p.kind === 'go') return checkGoProbe(io, p);
  if (p.kind === 'sh') {
    if (!io.exists(p.file)) return `probe script ${p.file} does not exist`;
    if (!io.read(p.file).includes(p.line)) return `probe line "${p.line}" is not in ${p.file}`;
    return null;
  }
  if (!io.exists(p.file)) return `probe file ${p.file} does not exist`;
  let sc;
  try { sc = JSON.parse(io.read(p.file)); } catch (e) { return `probe file ${p.file} is not JSON: ${e.message}`; }
  if (!Array.isArray(sc.steps) || !sc.steps.some((s) => s && s.id === p.step)) return `probe step "${p.step}" not in ${p.file}`;
  return null;
}

// The probes of a check: probes (a list, every one required) or probe.
const probesOf = (c) => (Array.isArray(c.probes) ? c.probes : c.probe == null ? [] : [c.probe]);

const entryKey = (kind, name) => `${kind} ${name}`;

function verify({ inventory, io, canary = true }) {
  const lines = makeLines(io);
  const failures = [];
  const rows = [];
  const fixes = [];
  const fail = (where, problem) => failures.push({ where, problem });
  if (!inventory || !Array.isArray(inventory.entries)) {
    fail('inventory', 'no entries array');
    return { rows, failures, fixes, scanResult: null, counts: { entries: 0, checks: 0, ok: 0, open: 0 } };
  }
  const shared = inventory.entries.filter((e) => e.entry && e.entry.kind === 'shared').map((e) => e.entry.name);
  const goFiles = io.goFiles();
  const goModule = io.exists('edge/go/go.mod') ? (/^module\s+(\S+)/m.exec(io.read('edge/go/go.mod')) || [])[1] || null : null;
  const scanResult = scan(goFiles.map((f) => ({ file: f, text: io.read(f) })), io.read(SCHEMA), shared, { canary, module: goModule });
  for (const p of scanResult.problems) fail('scan', p);

  const scanned = new Map(scanResult.entries.map((e) => [entryKey(e.kind, e.name), e]));
  const covered = new Map();
  const ids = new Set(), checkIds = new Set();
  let checks = 0, ok = 0, open = 0;
  const probeKinds = { scenario: 0, go: 0, sh: 0 };

  for (const [i, e] of inventory.entries.entries()) {
    const where = e.id || `entries[${i}]`;
    const row = { id: where, entry: e.entry || {}, effects: e.effects || [], reportRows: e.rows || [], checks: [], problems: [] };
    rows.push(row);
    const bad = (p) => { row.problems.push(p); fail(where, p); };
    if (!e.id) bad('entry has no id');
    else if (ids.has(e.id)) bad(`duplicate entry id ${e.id}`);
    ids.add(e.id);
    const en = e.entry || {};
    if (!KINDS.includes(en.kind)) bad(`entry.kind ${JSON.stringify(en.kind)} is not one of ${KINDS.join('|')}`);
    if (!en.name) bad('entry.name is empty');
    if (!Array.isArray(e.effects) || !e.effects.length) bad('effects is empty');
    const er = checkRef(lines, en.go, en.goExcerpt, 'entry.go');
    if (!er.ok) { bad(er.problem); if (er.movedTo) fixes.push({ obj: en, field: 'go', to: er.movedTo }); }
    // Scan pairing: every Go-backed entry must be one the scan found.
    const names = [en.name, ...(en.aliases || [])];
    const goBacked = en.go && /\.go:/.test(en.go);
    for (const n of names) {
      const s = scanned.get(entryKey(en.kind, n));
      if (s) {
        const set = covered.get(s) || new Set();
        (e.effects || []).forEach((x) => set.add(x));
        covered.set(s, set);
        if (goBacked && parseRef(en.go) && s.go && parseRef(en.go).file !== parseRef(s.go).file) bad(`entry.go is in ${parseRef(en.go).file}, the scan finds ${en.kind} ${n} handled in ${s.go}`);
      } else if (goBacked) {
        bad(`no Go ${en.kind} entry point "${n}" found by the scan (renamed or removed?)`);
      }
    }
    if (!Array.isArray(e.checks) || !e.checks.length) bad('entry has no checks');
    for (const [j, c] of (e.checks || []).entries()) {
      checks++;
      const cw = `${where}/${c.id || 'checks[' + j + ']'}`;
      const cr = { id: c.id, row: c.row, what: c.what, status: c.status, problems: [] };
      row.checks.push(cr);
      const cbad = (p) => { cr.problems.push(p); fail(cw, p); };
      if (!c.id) cbad('check has no id');
      else if (checkIds.has(`${where}/${c.id}`)) cbad(`duplicate check id ${c.id}`);
      checkIds.add(`${where}/${c.id}`);
      if (!c.what) cbad('check has no "what"');
      if (!['ok', 'open'].includes(c.status)) cbad(`status ${JSON.stringify(c.status)} is not "ok" or "open"`);
      if (c.status === 'open') { open++; cbad(`status open${c.finding ? ' (' + c.finding + ')' : ''}`); } else if (c.status === 'ok') ok++;
      if (!Number.isInteger(c.order)) cbad('order is not an integer');
      const jr = checkRef(lines, c.js, c.jsExcerpt, 'js');
      if (!jr.ok) { cbad(jr.problem); if (jr.movedTo) fixes.push({ obj: c, field: 'js', to: jr.movedTo }); }
      if (c.go === null) cbad('go is null: no Go counterpart yet');
      else {
        const gr = checkRef(lines, c.go, c.goExcerpt, 'go');
        if (!gr.ok) { cbad(gr.problem); if (gr.movedTo) fixes.push({ obj: c, field: 'go', to: gr.movedTo }); }
      }
      for (const [k, ref] of (c.refs || []).entries()) {
        const rr = checkRef(lines, ref.at, ref.excerpt, `refs[${k}]`);
        if (!rr.ok) { cbad(rr.problem); if (rr.movedTo) fixes.push({ obj: ref, field: 'at', to: rr.movedTo }); }
      }
      if (c.effect !== undefined && !(e.effects || []).includes(c.effect)) cbad(`effect ${JSON.stringify(c.effect)} is not one of the entry's effects`);
      if (c.probes !== undefined && c.probe !== undefined) cbad('check has both probe and probes; use one');
      if (c.probes !== undefined && (!Array.isArray(c.probes) || !c.probes.length)) cbad('probes is not a nonempty list');
      const probes = probesOf(c);
      if (!probes.length) cbad('probe is null');
      if (new Set(probes).size !== probes.length) cbad('probes lists the same probe twice');
      for (const probe of probes) {
        const pp = checkProbe(io, probe);
        if (pp) cbad(probes.length > 1 ? `probes: ${pp}` : pp);
        const kind = parseProbe(probe);
        if (kind) probeKinds[kind.kind]++;
      }
    }
  }

  // Coverage: every effect a Go entry point reaches needs an inventory entry.
  const missing = [];
  for (const s of scanResult.entries) {
    const have = covered.get(s) || new Set();
    for (const [effect, how] of Object.entries(s.effects)) {
      if (!have.has(effect)) {
        missing.push({ kind: s.kind, name: s.name, effect, how });
        const nameOnly = how.nameOnly && how.nameOnly.length ? `; name-only edge(s): ${how.nameOnly.join(', ')}` : '';
        fail(`${s.kind} ${s.name}`, `reaches ${effect} (${how.sink} at ${how.at}, via ${how.chain.join(' > ')}${nameOnly}) but no inventory entry lists it`);
      }
    }
    // Canary: a claimed sink effect the scan cannot reach means the row or the scan is stale.
    for (const effect of have) {
      if (SINK_EFFECTS.includes(effect) && !s.effects[effect]) fail(`${s.kind} ${s.name}`, `inventory lists effect ${effect}, but the scan finds no path from ${s.handler} to a ${effect} sink`);
    }
  }
  return { rows, failures, fixes, missing, scanResult, counts: { entries: inventory.entries.length, checks, ok, open, probes: probeKinds } };
}

// An excerpt sits on the first line of its range, so a moved anchor moves the
// whole range by the same distance.
function applyFixes(fixes) {
  for (const f of fixes) {
    const r = parseRef(f.obj[f.field]);
    const span = r.end - r.start;
    f.obj[f.field] = span ? `${r.file}:${f.to}-${f.to + span}` : `${r.file}:${f.to}`;
  }
}

// ---- Sealed PASS ----------------------------------------------------------

// `go test -v` output: one block per package, ended by its "ok <pkg>" or
// "FAIL <pkg>" line. A result line is "--- PASS: <Test> (" at the start of
// the line, a subtest result the same line indented.
function parseTestLog(log, text) {
  const blocks = [];
  let cur = { results: [], panics: 0 };
  const lines = text.split('\n');
  lines.forEach((l, i) => {
    let m;
    if ((m = /^(\s*)--- (PASS|FAIL|SKIP): (\S+) \(/.exec(l))) cur.results.push({ name: m[3], status: m[2], top: m[1] === '', line: i + 1 });
    else if ((m = /^(ok|FAIL)\s+([\w.\-/]+)(?:\s|$)/.exec(l))) { blocks.push({ log, pkg: m[2], status: m[1], end: i + 1, ...cur }); cur = { results: [], panics: 0 }; }
    else if ((m = /^\?\s+([\w.\-/]+)\s+\[no test files\]/.exec(l))) { blocks.push({ log, pkg: m[1], status: 'none', end: i + 1, ...cur }); cur = { results: [], panics: 0 }; }
    else if (/^panic: /.test(l)) cur.panics++;
  });
  return { log, lines, blocks };
}

// Every Go and shell probe of the inventory must show PASS in the given
// logs: a Go probe in a clean block of its own package (status ok, no
// --- FAIL, no panic, in every block of that package), a shell probe as an
// exact line of a log with no FAIL line. Scenario probes are parity probes;
// their evidence is the scenario run, so they are only counted here.
function requirePass(io, inventory, logs) {
  const parsed = logs.map((l) => parseTestLog(l.name, l.text));
  const probes = new Map();
  for (const e of inventory.entries || []) for (const c of e.checks || []) for (const probe of probesOf(c)) {
    if (!probes.has(probe)) probes.set(probe, []);
    probes.get(probe).push(`${e.id}/${c.id}`);
  }
  const results = [];
  let scenario = 0;
  for (const [probe, users] of probes) {
    const p = parseProbe(probe);
    if (!p) { results.push({ probe, users, ok: false, why: 'not a probe reference' }); continue; }
    if (p.kind === 'scenario') { scenario++; continue; }
    if (p.kind === 'sh') {
      const hit = parsed.map((g) => ({ g, i: g.lines.findIndex((l) => l.trim() === p.line) })).find((h) => h.i !== -1);
      if (!hit) { results.push({ probe, users, ok: false, why: `no line "${p.line}" in any log` }); continue; }
      const bad = hit.g.lines.findIndex((l) => /\bFAIL\b/.test(l));
      results.push(bad === -1 ? { probe, users, ok: true, at: `${hit.g.log}:${hit.i + 1}` } : { probe, users, ok: false, why: `${hit.g.log}:${bad + 1} is a FAIL line` });
      continue;
    }
    const pkg = goImportPath(io, p.dir);
    const blocks = parsed.flatMap((g) => g.blocks.filter((b) => b.pkg === pkg));
    if (!blocks.length) { results.push({ probe, users, ok: false, why: `no block for package ${pkg} in any log` }); continue; }
    const dirty = blocks.find((b) => b.status !== 'ok' || b.panics || b.results.some((r) => r.status === 'FAIL'));
    if (dirty) { results.push({ probe, users, ok: false, why: `package ${pkg} is not clean in ${dirty.log} (block ending at line ${dirty.end}: ${dirty.status}${dirty.panics ? ', panic' : ''})` }); continue; }
    const find = (name, top) => blocks.flatMap((b) => b.results.filter((r) => r.name === name && r.top === top && r.status === 'PASS').map((r) => `${b.log}:${r.line}`));
    const at = find(p.test, true);
    if (at.length !== 1) { results.push({ probe, users, ok: false, why: at.length ? `--- PASS: ${p.test} occurs ${at.length} times for ${pkg} (${at.join(', ')})` : `no "--- PASS: ${p.test} (" in package ${pkg}` }); continue; }
    if (p.sub) {
      const sat = find(`${p.test}/${p.sub}`, false);
      if (sat.length !== 1) { results.push({ probe, users, ok: false, why: sat.length ? `subtest PASS occurs ${sat.length} times` : `no "    --- PASS: ${p.test}/${p.sub} (" in package ${pkg}` }); continue; }
      results.push({ probe, users, ok: true, at: `${at[0]}, ${sat[0]}` });
      continue;
    }
    results.push({ probe, users, ok: true, at: at[0] });
  }
  return { results, scenario, failed: results.filter((r) => !r.ok) };
}

function requirePassText(rp) {
  const out = [];
  for (const r of rp.results) out.push(`${r.ok ? 'PASS' : 'MISS'} ${r.probe}  ${r.ok ? r.at : '! ' + r.why}  [${r.users.join(', ')}]`);
  out.push('', `${rp.results.length} Go and shell probe(s): ${rp.results.length - rp.failed.length} with a sealed PASS, ${rp.failed.length} without; ${rp.scenario} scenario probe(s) not checked here (parity evidence comes from the scenario run).`);
  return out.join('\n');
}

// ---- Output ---------------------------------------------------------------

function summary(result) {
  const out = [];
  const { counts } = result;
  for (const row of result.rows) {
    const o = row.checks.filter((c) => c.status === 'ok').length, op = row.checks.filter((c) => c.status === 'open').length;
    const bad = row.problems.length || row.checks.some((c) => c.problems.length);
    out.push(`${bad ? 'FAIL' : 'ok  '} ${row.id.padEnd(30)} ${(row.entry.kind || '?').padEnd(7)} ${row.entry.name || '?'} -> ${row.effects.join(',')}  [${o} ok / ${op} open]`);
    for (const p of row.problems) out.push(`       ! ${p}`);
    for (const c of row.checks) for (const p of c.problems) out.push(`       ! ${c.id}${c.row ? ' (report row ' + c.row + ')' : ''}: ${p}`);
  }
  const other = result.failures.filter((f) => f.where === 'scan' || / /.test(f.where) && !result.rows.some((r) => f.where === r.id || f.where.startsWith(r.id + '/')));
  if (other.length) {
    out.push('', 'Entry points and scan:');
    for (const f of other) out.push(`  ! ${f.where}: ${f.problem}`);
  }
  const pk = counts.probes || {};
  out.push('', `${counts.entries} entries, ${counts.checks} checks: ${counts.ok} ok, ${counts.open} open; probes: ${pk.scenario || 0} scenario, ${pk.go || 0} go, ${pk.sh || 0} sh; ${result.missing ? result.missing.length : 0} reached effect(s) without an entry; ${result.failures.length} failure(s).`);
  return out.join('\n');
}

const mdCell = (s) => String(s == null ? '—' : s).replace(/\|/g, '\\|').replace(/\n/g, ' ');
const short = (ref) => (ref ? ref.replace(/^conf\/full_raspberrypi_bcm27xx_bcm2712\/files\/usr\/share\/node-red\//, 'NR/').replace(/^conf\/full_raspberrypi_bcm27xx_bcm2712\/files\/usr\/share\/flows\.json/, 'flows.json').replace(/^edge\/go\/cmd\/osi-edge\//, 'GO/') : null);
const probeShort = (p) => (p ? p.replace(/^edge\/harness\/scenarios\//, '').replace(/^go:edge\/go\/cmd\/osi-edge#/, 'go:GO#').replace(/^go:edge\/go\//, 'go:') : null);

function markdown(inventory, result) {
  const L = [];
  const { counts } = result;
  L.push('# Dispatch inventory: where the Go port may send, publish or write');
  L.push('');
  L.push('Generated from `edge/contracts/dispatch-inventory.json` by `node edge/harness/verify-dispatch-inventory.js --write-markdown`. Do not edit this file by hand; edit the JSON and regenerate.');
  L.push('');
  L.push('The Go port must never send, publish or write where the shipped Node-RED backend does not (CHARTER §1.4). Each entry below is one Go entry point and the effects it ends in. Each check is a test Node-RED makes before the effect, with its JavaScript line, the Go line that makes the same test, and one or more probes. A scenario probe runs the same step on both backends (parity). A `go:` probe is a named Go test and an `sh:` probe a shell test line; they exercise the Go side only and need a sealed PASS (`--require-pass`). A check with several probes needs all of them.');
  L.push('');
  L.push('## Rules');
  L.push('');
  for (const r of inventory.rules || []) L.push(`${r}`), L.push('');
  L.push('## How a reviewer uses it');
  L.push('');
  for (const r of inventory.reviewerSteps || []) L.push(`- ${r}`);
  L.push('');
  L.push('## Keeping line numbers current');
  L.push('');
  for (const r of inventory.updateProcedure || []) L.push(`- ${r}`);
  L.push('');
  L.push('## Running the probes');
  L.push('');
  for (const r of inventory.probeNotes || []) L.push(`- ${r}`);
  L.push('');
  if ((inventory.probeEvidence || []).length) {
    L.push('## What the probes recorded');
    L.push('');
    L.push('Node-RED oracle recordings at the inventory\'s `checkedAt` commit; cassettes are not committed.');
    L.push('');
    for (const r of inventory.probeEvidence) L.push(`- ${r}`);
    L.push('');
  }
  L.push('## Effect sinks the verifier scans for');
  L.push('');
  for (const r of inventory.sinkNotes || []) L.push(`- ${r}`);
  L.push('');
  L.push('## Status');
  L.push('');
  const pk = counts.probes || {};
  L.push(`${counts.entries} entries, ${counts.checks} checks: ${counts.ok} ok, ${counts.open} open. Probes: ${pk.scenario || 0} scenario (parity), ${pk.go || 0} go, ${pk.sh || 0} sh. A check is open when Go has no counterpart yet (go is null) or the probe is missing; the verifier fails until every check is ok.`);
  L.push('');
  const openChecks = [];
  for (const e of inventory.entries) for (const c of e.checks || []) if (c.status === 'open') openChecks.push([e, c]);
  if (openChecks.length) {
    L.push('| Entry | Check | Finding | Note |');
    L.push('|---|---|---|---|');
    for (const [e, c] of openChecks) L.push(`| ${mdCell(e.id)} | ${mdCell(c.id)} | ${mdCell(c.finding)} | ${mdCell(c.note)} |`);
    L.push('');
  }
  L.push('## Entries');
  L.push('');
  L.push('Paths: `NR/` is `conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/`, `flows.json` is `conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/flows.json`, `GO/` is `edge/go/cmd/osi-edge/`, probes are under `edge/harness/scenarios/`. "Row" is the row number in the 24 Nov dispatch review.');
  L.push('');
  L.push('| Entry | Kind | Name | Go | Effects | Checks |');
  L.push('|---|---|---|---|---|---|');
  for (const e of inventory.entries) {
    const o = (e.checks || []).filter((c) => c.status === 'ok').length, op = (e.checks || []).filter((c) => c.status === 'open').length;
    const names = [e.entry.name, ...(e.entry.aliases || [])].map((n) => '`' + n + '`').join(', ');
    L.push(`| [${e.id}](#${e.id}) | ${e.entry.kind} | ${mdCell(names)} | \`${short(e.entry.go)}\` | ${e.effects.join(', ')} | ${o} ok / ${op} open |`);
  }
  L.push('');
  for (const e of inventory.entries) {
    L.push(`### ${e.id}`);
    L.push('');
    const names = [e.entry.name, ...(e.entry.aliases || [])].map((n) => '`' + n + '`').join(', ');
    L.push(`${e.entry.kind} ${names}, Go \`${short(e.entry.go)}\`. Effects: ${e.effects.join(', ')}.${e.boundary ? ' ' + e.boundary : ''}`);
    L.push('');
    L.push('| # | Row | Check | JS | Go | Probe | Status |');
    L.push('|---|---|---|---|---|---|---|');
    for (const c of e.checks || []) {
      const st = c.status === 'open' ? `**open**${c.finding ? ' (' + c.finding + ')' : ''}` : 'ok';
      const probes = probesOf(c);
      L.push(`| ${c.order} | ${mdCell(c.row)} | ${c.effect ? '[' + c.effect + '] ' : ''}${mdCell(c.what)}${c.note ? ' *' + mdCell(c.note) + '*' : ''} | \`${mdCell(short(c.js))}\` | ${c.go ? '`' + mdCell(short(c.go)) + '`' : '**none**'} | ${probes.length ? probes.map((p) => '`' + mdCell(probeShort(p)) + '`').join('<br>') : '**none**'} | ${st} |`);
    }
    L.push('');
  }
  return L.join('\n').trimEnd();
}

function scanText(result) {
  const out = [];
  for (const e of result.scanResult.entries) {
    out.push(`${e.kind} ${e.name}  [${e.recv ? '(' + e.recv + ').' : ''}${e.handler} ${e.go || '?'}]`);
    for (const v of e.sites || []) out.push(`    ${v.effect}: ${v.sink} at ${v.at} via ${v.chain.join(' > ')}${v.nameOnly && v.nameOnly.length ? ' (name-only: ' + v.nameOnly.join(', ') + ')' : ''}`);
    for (const [k, v] of Object.entries(e.viaShared || {})) out.push(`    shared ${k} via ${v.join(' > ')}`);
  }
  const { gated = [], ambiguous = [], unshipped = [] } = result.scanResult;
  if (unshipped.length) out.push('', `Go files outside the stock build (not scanned): ${unshipped.join(', ')}`);
  const off = gated.filter((t) => t.tier !== 'stock');
  if (off.length) {
    out.push('', 'Route tables ServeHTTP consults behind a gate no stock code sets (not walked):');
    for (const t of off) out.push(`  ${t.table} gated at ${t.gate} by unset b.${t.unset.join(', b.')}`);
  }
  out.push('', `${ambiguous.length} selector(s) resolved by name only (receiver type not known to the scan); ${ambiguous.filter((a) => a.candidates.length > 1).length} of them match more than one method. A reach through one is marked "name-only" above.`);
  return out.join('\n');
}

function main(argv) {
  const io = repoIO();
  const inventory = JSON.parse(io.read(INVENTORY));
  const result = verify({ inventory, io });
  if (argv.includes('--scan')) { console.log(scanText(result)); return 0; }
  if (argv.includes('--fix-lines')) {
    applyFixes(result.fixes);
    fs.writeFileSync(path.join(ROOT, INVENTORY), JSON.stringify(inventory, null, 2) + '\n');
    console.log(`rewrote ${result.fixes.length} reference(s) in ${INVENTORY}`);
    return 0;
  }
  if (argv.includes('--markdown')) { process.stdout.write(markdown(inventory, result) + '\n'); return 0; }
  if (argv.includes('--write-markdown')) {
    fs.writeFileSync(path.join(ROOT, MARKDOWN), markdown(inventory, result) + '\n');
    console.log('wrote ' + MARKDOWN);
    return 0;
  }
  console.log(summary(result));
  const at = argv.indexOf('--require-pass');
  if (at !== -1) {
    const files = (argv[at + 1] || '').split(',').filter(Boolean);
    if (!files.length) { console.error('--require-pass needs a comma-separated list of test logs'); return 2; }
    const rp = requirePass(io, inventory, files.map((f) => ({ name: f, text: fs.readFileSync(f, 'utf8') })));
    console.log('', 'Sealed PASS:', '', requirePassText(rp));
    return result.failures.length || rp.failed.length ? 1 : 0;
  }
  return result.failures.length ? 1 : 0;
}

if (require.main === module) process.exitCode = main(process.argv.slice(2));

module.exports = { verify, markdown, summary, parseRef, checkRef, repoIO, applyFixes, parseProbe, checkProbe, probesOf, parseTestLog, requirePass, requirePassText, goImportPath, INVENTORY, MARKDOWN };
