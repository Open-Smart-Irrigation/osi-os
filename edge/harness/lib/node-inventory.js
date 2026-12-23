'use strict';
// Node-RED → Go inventory (plan v2 item 1): which HTTP routes, enabled injects
// and MQTT nodes of a pinned Node-RED flows.json have a production Go
// counterpart, and a ratchet against the versioned known-gaps list
// (edge/harness/node-inventory-gaps.json). Pure functions over file text; the
// CLI (edge/harness/verify-node-inventory.js) supplies the inputs, so tests run
// on in-memory fixtures.
//
// Go side, static: registrations are calls to register, registerWithCatch,
// registerTimer and registerCalendarTimer inside func init, and route tables
// that ServeHTTP consults through lookupIn behind an if. A table counts as
// production only when every backend field its gate reads is assigned, in
// stock (non-test, stock build tag) code, a value that provably enables it
// (gateFieldEnabled); nil and false leave a field unset. Anything the
// resolver cannot evaluate is a problem, never a silent skip.
//
// Once and manual injects and MQTT consumers have no registration to match by
// name. The list traces each one to its effects: a downstream Node-RED node
// (checked against the pinned wiring) and the stock Go code that performs the
// same effect (anchors: a file and a text that must occur in its code, comments
// removed). An effect with no anchor is a gap; a consumer or inject with no
// trace is a gap too.
const crypto = require('node:crypto');
const { parseGoFile } = require('./dispatch-scan');

// ---- Pins ----------------------------------------------------------------

const sha256 = (buf) => crypto.createHash('sha256').update(buf).digest('hex');
const gitBlobId = (buf) => crypto.createHash('sha1').update(Buffer.from(`blob ${buf.length}\u0000`)).update(buf).digest('hex');

// ---- Node-RED ------------------------------------------------------------

// Express as Node-RED configures it: case-insensitive, optional trailing
// slash, ":name" segments match any one segment.
function normPath(p) {
  let s = String(p).toLowerCase();
  while (s.length > 1 && s.endsWith('/')) s = s.slice(0, -1);
  return s.split('/').map((seg) => (seg.startsWith(':') ? ':' : seg)).join('/');
}
const httpKey = (method, p) => `${String(method).toUpperCase()} ${normPath(p)}`;
const recurring = (n) => String(n.repeat || '').trim() !== '' || String(n.crontab || '').trim() !== '';

// Does a route pattern reach a path? ":" matches any one segment on either
// side, a trailing "*" matches the rest.
function pathMatches(pattern, p) {
  const a = normPath(pattern).split('/'), b = normPath(p).split('/');
  for (let i = 0; i < a.length; i++) {
    if (a[i] === '*') return true;
    if (i >= b.length) return false;
    if (a[i] !== ':' && b[i] !== ':' && a[i] !== b[i]) return false;
  }
  return a.length === b.length;
}

// Items: {family, id, key, nodes, tab, source, topic?, broker?}. id is the
// stable identity the known-gaps list uses. traced: the once and manual
// injects and the MQTT consumers, compared through the list's traces.
function extractNode(flows) {
  if (!Array.isArray(flows)) throw new Error('flows.json is not an array of nodes');
  const tabs = new Map(flows.filter((n) => n && n.type === 'tab').map((n) => [n.id, n]));
  const brokers = new Map(flows.filter((n) => n && n.type === 'mqtt-broker').map((n) => [n.id, `${n.name || n.id} ${n.broker || ''}:${n.port || ''}`.trim()]));
  const tabOf = (n) => (tabs.get(n.z) || {}).label || n.z || '';
  const off = (n) => n.d === true || Boolean(tabs.get(n.z) && tabs.get(n.z).disabled === true);
  const offTabs = (list) => [...new Set(list.filter(off).map(tabOf))];
  const items = new Map();
  const add = (family, id, key, n, extra = {}) => {
    const have = items.get(id);
    if (have) { have.nodes.push(n.id); return; }
    items.set(id, { family, id, key, nodes: [n.id], tab: tabOf(n), source: `flows.json#${n.id}`, ...extra });
  };

  const http = flows.filter((n) => n && n.type === 'http in');
  const httpLive = http.filter((n) => !off(n));
  for (const n of httpLive) add('http', `http ${String(n.method).toUpperCase()} ${n.url}`, httpKey(n.method, n.url), n);

  const inject = flows.filter((n) => n && n.type === 'inject');
  const injectLive = inject.filter((n) => !off(n));
  const injectRecurring = injectLive.filter(recurring);
  for (const n of injectRecurring) add('timer', `timer ${n.id}`, n.id, n, { cadence: n.crontab ? `cron ${n.crontab}` : `${n.repeat} s` });
  // Not recurring: "once" fires after start-up; "manual" only from the
  // editor's button.
  const injectOnce = injectLive.filter((n) => !recurring(n) && n.once === true);
  const injectManual = injectLive.filter((n) => !recurring(n) && n.once !== true);

  const mqttIn = flows.filter((n) => n && n.type === 'mqtt in');
  const mqttOut = flows.filter((n) => n && n.type === 'mqtt out');
  const mqttInLive = mqttIn.filter((n) => !off(n)), mqttOutLive = mqttOut.filter((n) => !off(n));
  for (const n of mqttOutLive) {
    const topic = String(n.topic || '').trim();
    const broker = brokers.get(n.broker) || n.broker || '';
    if (topic) add('mqtt', `mqtt-out ${topic}`, `out ${topic}`, n, { topic, broker });
    else add('mqtt', `mqtt-out #${n.id}`, null, n, { topic: null, broker });
  }

  // Each consumer on its own: several share one topic but not one effect.
  const traced = [
    ...injectOnce.map((n) => ({ family: 'inject', kind: 'once', n })),
    ...injectManual.map((n) => ({ family: 'inject', kind: 'manual', n })),
    ...mqttInLive.map((n) => ({ family: 'mqtt-in', kind: 'consumer', n, topic: String(n.topic || '').trim() || null })),
  ].map(({ n, ...t }) => ({ ...t, node: n.id, tab: tabOf(n), source: `flows.json#${n.id}` }));

  // Downstream wiring (wires only; link nodes end a trace).
  const byId = new Map(flows.filter((n) => n && n.id).map((n) => [n.id, n]));
  const downstream = (id) => {
    const seen = new Set(), todo = [id];
    while (todo.length) {
      const x = todo.pop();
      for (const w of ((byId.get(x) || {}).wires || []).flat()) if (!seen.has(w)) { seen.add(w); todo.push(w); }
    }
    return seen;
  };

  const isOptions = (n) => String(n.method).toUpperCase() === 'OPTIONS';
  const counts = {
    httpNodes: http.length,
    httpPairs: new Set(http.map((n) => `${String(n.method).toUpperCase()} ${n.url}`)).size,
    httpNonOptions: http.filter((n) => !isOptions(n)).length,
    httpLive: httpLive.length,
    httpLiveOptions: httpLive.filter(isOptions).length,
    httpLiveNonOptions: httpLive.filter((n) => !isOptions(n)).length,
    injectNodes: inject.length,
    injectLive: injectLive.length,
    injectRecurring: injectRecurring.length,
    injectOnce: injectOnce.length,
    injectManual: injectManual.length,
    mqttIn: mqttIn.length,
    mqttInLive: mqttInLive.length,
    mqttOut: mqttOut.length,
    mqttOutLive: mqttOutLive.length,
  };
  const disabled = {
    tabs: [...tabs.values()].filter((t) => t.disabled === true).map((t) => t.label),
    http: offTabs(http), inject: offTabs(inject), mqttIn: offTabs(mqttIn), mqttOut: offTabs(mqttOut),
  };
  const liveHttp = httpLive.map((n) => ({ id: n.id, method: String(n.method).toUpperCase(), url: n.url }));
  return { items: [...items.values()], traced, downstream, liveHttp, counts, disabled };
}

// ---- Go text helpers -----------------------------------------------------

// Split at a top-level separator, outside strings and brackets.
function splitTop(text, sep) {
  const out = [];
  let depth = 0, start = 0;
  for (let i = 0; i < text.length; i++) {
    const c = text[i];
    if (c === '"' || c === '\'' || c === '`') { i = skipString(text, i); continue; }
    if ('([{'.includes(c)) depth++;
    else if (')]}'.includes(c)) depth--;
    else if (c === sep && depth === 0) { out.push(text.slice(start, i)); start = i + 1; }
  }
  out.push(text.slice(start));
  return out.map((s) => s.trim()).filter((s, i, all) => s !== '' || i < all.length - 1);
}

// Index of the closing quote of the string that opens at i.
function skipString(text, i) {
  const q = text[i];
  let j = i + 1;
  while (j < text.length && text[j] !== q) {
    if (q !== '`' && text[j] === '\\') j++;
    j++;
  }
  return j;
}

// The bracket that closes the one at open ("(", "[" or "{"), or -1.
function closeOf(text, open) {
  let depth = 0;
  for (let i = open; i < text.length; i++) {
    const c = text[i];
    if (c === '"' || c === '\'' || c === '`') { i = skipString(text, i); continue; }
    if ('([{'.includes(c)) depth++;
    else if (')]}'.includes(c) && --depth === 0) return i;
  }
  return -1;
}

const lineAt = (text, index) => text.slice(0, index).split('\n').length;

// Build constraints. Production is linux/arm64 with cgo; eventtrace is the
// harness-only build. A file outside both builds is ignored.
const STOCK_TAGS = ['linux', 'arm64', 'unix', 'cgo'];
const TEST_TAGS = ['eventtrace'];
function buildConstraint(text) {
  const head = text.split(/^package\s/m)[0];
  const m = /^\/\/go:build\s+(.+)$/m.exec(head);
  return m ? m[1].trim() : null;
}
function evalConstraint(expr, tags) {
  if (expr == null) return true;
  const js = expr.replace(/[A-Za-z0-9_.]+/g, (t) => (tags.includes(t) || /^go1\.\d+$/.test(t) ? 'true' : 'false'));
  if (!/^(?:true|false|[!&|()\s])+$/.test(js)) throw new Error(`cannot evaluate //go:build ${expr}`);
  return Function(`"use strict"; return (${js});`)();
}
// Go's implicit file-name constraints: name_GOOS.go, name_GOARCH.go,
// name_GOOS_GOARCH.go.
const GOOS = ['aix', 'android', 'darwin', 'dragonfly', 'freebsd', 'hurd', 'illumos', 'ios', 'js', 'linux', 'nacl', 'netbsd', 'openbsd', 'plan9', 'solaris', 'wasip1', 'windows', 'zos'];
const GOARCH = ['386', 'amd64', 'arm', 'arm64', 'loong64', 'mips', 'mips64', 'mips64le', 'mipsle', 'ppc64', 'ppc64le', 'riscv64', 's390x', 'wasm'];
function nameMatches(file, tags) {
  const parts = file.replace(/^.*\//, '').replace(/\.go$/, '').split('_').slice(1);
  const last = parts[parts.length - 1], prev = parts[parts.length - 2];
  if (GOARCH.includes(last)) return tags.includes(last) && (!GOOS.includes(prev) || tags.includes(prev));
  if (GOOS.includes(last)) return tags.includes(last);
  return true;
}
function tierOf(text, file = '') {
  if (!nameMatches(file, STOCK_TAGS)) return 'none';
  const c = buildConstraint(text);
  if (evalConstraint(c, STOCK_TAGS)) return 'stock';
  if (evalConstraint(c, [...STOCK_TAGS, ...TEST_TAGS])) return 'test';
  return 'none';
}

// ---- Go string evaluation ------------------------------------------------

function goString(term) {
  if (/^`[^`]*`$/.test(term)) return term.slice(1, -1);
  if (/^"(?:[^"\\]|\\.)*"$/.test(term)) {
    try { return JSON.parse(term); } catch { return null; }
  }
  return null;
}

// Package-level declarations of one package directory.
function packageIndex(parsed) {
  const pkgs = new Map();
  for (const f of parsed) {
    const dir = f.file.replace(/\/[^/]*$/, '');
    const key = `${dir}#${f.pkg}`;
    if (!pkgs.has(key)) pkgs.set(key, { key, dir, name: f.pkg, consts: new Map(), vars: new Map(), types: new Map(), funcs: new Map() });
    const pkg = pkgs.get(key);
    const lines = f.code.split('\n');
    for (let i = 0; i < lines.length; i++) {
      let m;
      if ((m = /^const\s+(\w+)(?:\s+[\w.]+)?\s*=\s*(.+)$/.exec(lines[i]))) pkg.consts.set(m[1], m[2].trim());
      else if (/^const\s*\(\s*$/.test(lines[i])) {
        for (i++; i < lines.length && !/^\)/.test(lines[i]); i++) {
          if ((m = /^\s*(\w+)(?:\s+[\w.]+)?\s*=\s*(.+)$/.exec(lines[i]))) pkg.consts.set(m[1], m[2].trim());
        }
      } else if ((m = /^var\s+(\w+)(?:\s+[\w.[\]*]+)?\s*=\s*/.exec(lines[i]))) {
        // Keep the whole initializer: from "=" to the end of its brackets.
        const at = lineStart(f.code, i) + m[0].length;
        const brace = f.code.indexOf('{', at);
        const nl = f.code.indexOf('\n', at);
        const end = brace !== -1 && (nl === -1 || brace < nl) ? closeOf(f.code, brace) + 1 : (nl === -1 ? f.code.length : nl);
        pkg.vars.set(m[1], { expr: f.code.slice(at, end).trim(), file: f.file, line: i + 1 });
      } else if ((m = /^type\s+(\w+)\s+struct\s*\{/.exec(lines[i]))) {
        const open = lineStart(f.code, i) + lines[i].indexOf('{');
        const body = f.code.slice(open + 1, closeOf(f.code, open));
        const fields = [];
        // "a, b string" or "a string"; an embedded field ("*T", "pkg.T") has
        // no name and is not counted.
        for (const decl of body.split(/[;\n]/)) {
          const d = /^\s*(\w+(?:\s*,\s*\w+)*)\s+[^\s,]/.exec(decl);
          if (d) d[1].split(',').map((x) => x.trim()).filter(Boolean).forEach((x) => fields.push(x));
        }
        pkg.types.set(m[1], fields);
      }
    }
    for (const fn of f.funcs) if (!fn.recv) pkg.funcs.set(fn.name, fn);
  }
  return pkgs;
}

function lineStart(code, lineIndex) {
  let at = 0;
  for (let i = 0; i < lineIndex; i++) at = code.indexOf('\n', at) + 1;
  return at;
}

// Evaluate a Go string expression: literals, package constants (qualified or
// not), local names bound in env, a.b fields of bound structs, joined by +.
// Returns a string or null.
function evalStr(expr, ctx, env = {}, seen = new Set()) {
  if (expr == null) return null;
  const terms = splitTop(String(expr).trim(), '+');
  let out = '';
  for (const t of terms) {
    const lit = goString(t);
    if (lit != null) { out += lit; continue; }
    let m, v = null;
    if ((m = /^(\w+)$/.exec(t))) {
      if (Object.prototype.hasOwnProperty.call(env, m[1])) v = typeof env[m[1]] === 'string' ? env[m[1]] : null;
      else v = constValue(ctx.pkg, m[1], ctx, seen);
    } else if ((m = /^(\w+)\.(\w+)$/.exec(t))) {
      const bound = env[m[1]];
      if (bound && typeof bound === 'object') v = typeof bound[m[2]] === 'string' ? bound[m[2]] : null;
      else {
        const other = [...ctx.pkgs.values()].find((p) => p.name === m[1]);
        if (other) v = constValue(other, m[2], ctx, seen);
      }
    }
    if (v == null) return null;
    out += v;
  }
  return out;
}

function constValue(pkg, name, ctx, seen) {
  const tag = `${pkg.key}.${name}`;
  if (seen.has(tag)) return null;
  const expr = pkg.consts.has(name) ? pkg.consts.get(name) : (pkg.vars.has(name) ? pkg.vars.get(name).expr : null);
  if (expr == null) return null;
  return evalStr(expr, { ...ctx, pkg }, {}, new Set([...seen, tag]));
}

// Values a range clause iterates: strings, or field maps for a struct slice.
function rangeValues(rangeExpr, ctx, env) {
  let elems, typeName;
  const lit = /^\[\](\w+)\s*\{/.exec(rangeExpr);
  if (lit) {
    typeName = lit[1];
    const open = rangeExpr.indexOf('{');
    elems = splitTop(rangeExpr.slice(open + 1, closeOf(rangeExpr, open)), ',').filter(Boolean);
  } else if (/^\w+$/.test(rangeExpr) && ctx.pkg.vars.has(rangeExpr)) {
    return rangeValues(ctx.pkg.vars.get(rangeExpr).expr, ctx, env);
  } else return null;
  if (typeName === 'string') {
    const vals = elems.map((e) => evalStr(e, ctx, env));
    return vals.every((v) => v != null) ? vals : null;
  }
  const fields = ctx.pkg.types.get(typeName);
  if (!fields) return null;
  return elems.map((e) => structValue(e, fields, ctx, env));
}

// A struct literal "{...}" as {field: string|null}.
function structValue(lit, fields, ctx, env) {
  const s = lit.trim();
  if (!s.startsWith('{') || closeOf(s, 0) !== s.length - 1) return null;
  const parts = splitTop(s.slice(1, -1), ',').filter(Boolean);
  const out = {};
  const keyed = parts.length && /^\w+\s*:(?!=)/.test(parts[0]);
  parts.forEach((p, i) => {
    let name = fields[i], value = p;
    if (keyed) {
      const m = /^(\w+)\s*:\s*([\s\S]*)$/.exec(p);
      if (!m) return;
      [, name, value] = m;
    }
    if (!name) return;
    out[name] = value.trim();
  });
  // Evaluate string-valued fields; keep the raw expression under "$name".
  const val = {};
  for (const [k, v] of Object.entries(out)) { val[k] = evalStr(v, ctx, env); val['$' + k] = v; }
  return val;
}

// Environments under which a call at `index` in fn runs: one per combination
// of enclosing range-loop values, with the function's earlier `x := expr`
// assignments applied. null when a loop cannot be resolved.
function callEnvs(f, fn, index, ctx) {
  const start = lineStart(f.code, fn.line - 1);
  const before = f.code.slice(start, index);
  const loops = [];
  const re = /\bfor\s+(?:_|\w+)\s*,\s*(\w+)\s*:=\s*range\s+/g;
  let m;
  while ((m = re.exec(before))) {
    const exprStart = start + m.index + m[0].length;
    let i = exprStart;
    if (f.code.startsWith('[]', i)) i = closeOf(f.code, f.code.indexOf('{', i)) + 1;
    const open = f.code.indexOf('{', i);
    const close = closeOf(f.code, open);
    if (open < index && index < close) loops.push({ name: m[1], expr: f.code.slice(exprStart, open).trim() });
  }
  let envs = [{}];
  for (const loop of loops) {
    const next = [];
    for (const env of envs) {
      const vals = rangeValues(loop.expr, ctx, env);
      if (!vals) return null;
      for (const v of vals) next.push({ ...env, [loop.name]: v });
    }
    envs = next;
  }
  const assigns = [...before.matchAll(/^\s*(\w+)\s*:=\s*(.+)$/gm)];
  return envs.map((env) => {
    const e = { ...env };
    for (const a of assigns) {
      const v = evalStr(a[2], ctx, e);
      if (v != null) e[a[1]] = v;
    }
    return e;
  });
}

// Arguments of the call whose "(" is at open.
function callArgs(code, open) {
  const close = closeOf(code, open);
  if (close === -1) return null;
  return splitTop(code.slice(open + 1, close), ',');
}

// ---- Go extraction -------------------------------------------------------

const HTTP_REG = ['register', 'registerWithCatch'];
const TIMER_REG = ['registerTimer', 'registerCalendarTimer'];
const REG_RE = /(?<![\w.])(register|registerWithCatch|registerTimer|registerCalendarTimer)\s*\(/g;

// files: [{file, text}]. Returns {http, timers, subscribe, publish, tables,
// problems}; http and timers are [{key|name, tier, at, via}], tier "stock"
// (production) or "test".
function extractGo(files) {
  const problems = [];
  const parsed = [];
  for (const f of files) {
    if (!/\.go$/.test(f.file) || /_test\.go$/.test(f.file) || /(^|\/)(vendor|testdata)\//.test(f.file)) continue;
    let tier;
    try { tier = tierOf(f.text, f.file); } catch (e) { problems.push(`${f.file}: ${e.message}`); continue; }
    if (tier === 'none') continue;
    parsed.push({ ...parseGoFile(f.file, f.text), tier });
  }
  const pkgs = packageIndex(parsed);
  const ctxFor = (f) => ({ pkgs, pkg: pkgs.get(`${f.file.replace(/\/[^/]*$/, '')}#${f.pkg}`) });
  const http = [], timers = [], subscribe = [], publish = new Set(), tables = [];

  for (const f of parsed) {
    const ctx = ctxFor(f);
    for (const m of f.code.matchAll(REG_RE)) {
      const line = lineAt(f.code, m.index);
      const at = `${f.file}:${line}`;
      if (/^func\s/.test(f.code.split('\n')[line - 1])) continue;
      const fn = f.funcs.find((x) => line >= x.line && line <= x.endLine);
      if (fn && !fn.recv && [...HTTP_REG, ...TIMER_REG].includes(fn.name)) continue; // the helpers themselves
      if (!fn || fn.recv || fn.name !== 'init') { problems.push(`${at}: ${m[1]}(...) outside func init; extend edge/harness/lib/node-inventory.js`); continue; }
      const args = callArgs(f.code, m.index + m[0].length - 1);
      const envs = args && callEnvs(f, fn, m.index, ctx);
      if (!args || !envs) { problems.push(`${at}: cannot resolve the range loop around ${m[1]}(...); extend edge/harness/lib/node-inventory.js`); continue; }
      for (const env of envs) {
        if (HTTP_REG.includes(m[1])) {
          const method = evalStr(args[0], ctx, env), pattern = evalStr(args[1], ctx, env);
          if (method == null || pattern == null) { problems.push(`${at}: cannot resolve ${m[1]}(${args[0]}, ${args[1]}, ...); extend edge/harness/lib/node-inventory.js`); continue; }
          http.push({ key: httpKey(method, pattern), method, pattern, tier: f.tier, at, via: 'init' });
        } else {
          const name = evalStr(args[0], ctx, env);
          if (name == null) { problems.push(`${at}: cannot resolve timer name ${args[0]}; extend edge/harness/lib/node-inventory.js`); continue; }
          timers.push({ name, tier: f.tier, at });
        }
      }
    }
    if (f.tier !== 'stock') continue;
    for (const m of f.code.matchAll(/\.Subscribe\s*\(/g)) {
      const args = callArgs(f.code, m.index + m[0].length - 1);
      const topic = args && evalStr(args[0], ctx);
      const at = `${f.file}:${lineAt(f.code, m.index)}`;
      if (topic == null) problems.push(`${at}: cannot resolve the MQTT subscription topic; extend edge/harness/lib/node-inventory.js`);
      else subscribe.push({ topic, at });
    }
    // Static topic shapes for the report only: "a/" + x + "/b" → a/+/b.
    for (const m of f.code.matchAll(/"((?:devices|application)\/)"((?:\s*\+\s*[^"\n+]+?\s*\+\s*"[^"\n]*")+)/g)) {
      const rest = [...m[2].matchAll(/\+\s*[^"\n+]+?\s*\+\s*"([^"\n]*)"/g)].map((x) => '+' + x[1]).join('');
      publish.add(m[1] + rest);
    }
  }

  // Gated route tables consulted by ServeHTTP.
  const stockFiles = parsed.filter((f) => f.tier === 'stock');
  const serve = parsed.flatMap((f) => f.funcs.map((fn) => ({ f, fn }))).find(({ fn }) => fn.name === 'ServeHTTP' && fn.recv === 'backend');
  if (!serve) problems.push('no (*backend).ServeHTTP found; the gated route tables cannot be checked');
  else {
    const { f, fn } = serve;
    const ctx = ctxFor(f);
    const methods = new Set(parsed.flatMap((x) => x.funcs).filter((x) => x.recv === 'backend').map((x) => x.name));
    const lines = fn.body.split('\n');
    lines.forEach((ln, i) => {
      const m = /\blookupIn\s*\(\s*(\w+)\s*,/.exec(ln);
      if (!m) return;
      const at = `${f.file}:${fn.line + i}`;
      let g = i;
      while (g >= 0 && !/^\s*if\s/.test(lines[g])) g--;
      if (g < 0) { problems.push(`${at}: lookupIn(${m[1]}) has no enclosing if; extend edge/harness/lib/node-inventory.js`); return; }
      const cond = lines[g].replace(/^\s*if\s+/, '').replace(/\{\s*$/, '');
      const fields = new Set(), reads = [cond];
      for (const r of cond.matchAll(/\bb\.(\w+)/g)) {
        if (methods.has(r[1])) {
          const body = parsed.flatMap((x) => x.funcs).find((x) => x.recv === 'backend' && x.name === r[1]).body;
          reads.push(body);
          for (const s of body.matchAll(/\bb\.(\w+)/g)) if (!methods.has(s[1])) fields.add(s[1]);
        } else fields.add(r[1]);
      }
      const gate = `${f.file}:${fn.line + g}`;
      const unset = [...fields].filter((x) => !gateFieldEnabled(x, reads, stockFiles, (p) => problems.push(`${p} (gate of ${m[1]} at ${gate}); extend edge/harness/lib/node-inventory.js`)));
      const table = ctx.pkg.vars.get(m[1]);
      const entry = { table: m[1], at, gate, fields: [...fields], unset, tier: fields.size && !unset.length ? 'stock' : 'test', routes: [] };
      tables.push(entry);
      if (!fields.size) { problems.push(`${entry.gate}: the gate of ${m[1]} reads no backend field; extend edge/harness/lib/node-inventory.js`); return; }
      if (!table) { problems.push(`${at}: route table ${m[1]} not found; extend edge/harness/lib/node-inventory.js`); return; }
      const tctx = { pkgs, pkg: ctx.pkg };
      const routeFields = ctx.pkg.types.get('route') || ['method', 'segments', 'handler', 'catch'];
      const open = table.expr.indexOf('{');
      for (const el of splitTop(table.expr.slice(open + 1, closeOf(table.expr, open)), ',').filter(Boolean)) {
        const r = routeOf(el, routeFields, tctx);
        if (!r) { problems.push(`${table.file}:${table.line}: cannot resolve route ${el.split('\n')[0].slice(0, 80)} in ${m[1]}; extend edge/harness/lib/node-inventory.js`); continue; }
        entry.routes.push(r);
        http.push({ key: httpKey(r.method, r.pattern), method: r.method, pattern: r.pattern, tier: entry.tier, at: `${table.file}:${table.line}`, via: `${m[1]} gated at ${entry.gate} by ${entry.unset.length ? 'unset ' : ''}b.${(entry.unset.length ? entry.unset : entry.fields).join(', b.')}` });
      }
    });
  }
  const sources = parsed.map((f) => ({ file: f.file, tier: f.tier, code: f.code }));
  return { http, timers, subscribe, publish: [...publish].sort(), tables, sources, problems };
}

// ---- Gate fields ---------------------------------------------------------

// How a gate reads backend field x, over the condition and the bodies of the
// backend methods it calls: "nonnil" (b.x != nil), "bool" (b.x as a plain
// operand of && or ||), or "other" (b.x.f, !b.x, b.x == ..., anything else).
function gateReads(texts, x) {
  const kinds = new Set();
  for (const t of texts) {
    for (const m of t.matchAll(new RegExp(`\\bb\\.${x}\\b(?!\\s*\\()`, 'g'))) {
      const before = t.slice(0, m.index).trimEnd(), after = t.slice(m.index + m[0].length);
      const lead = before === '' || /(&&|\|\||\(|\bif|\breturn)$/.test(before);
      if (lead && /^\s*!=\s*nil\b/.test(after)) kinds.add('nonnil');
      else if (lead && /^\s*(&&|\|\||[)};{]|$)/.test(after)) kinds.add('bool');
      else kinds.add('other');
    }
  }
  return kinds;
}

// What an assigned Go value is, without types: nil, false, true, a value that
// is never nil (&T{...}, new(T), make(...), a func literal), or unknown.
function assignedValue(rhs) {
  const s = String(rhs).trim();
  if (s === 'nil' || s === 'false' || s === 'true') return s;
  // A constructor prefix alone is insufficient: a following field or
  // invocation can return nil, even when the literal itself cannot.
  const match = /^(?:&\s*[\w.]+\s*\{|(?:new|make)\s*\(|func\s*\([^{}]*\)\s*[^{}]*\{)/.exec(s);
  if (match && closeOf(s, match[0].length - 1) === s.length - 1) return 'nonnil';
  return 'unknown';
}

// Stock assignments of field x: ".x = v" (v through a multiline literal) and
// "x: v" inside a backend{...} literal.
function gateAssignments(stockFiles, x) {
  const out = [];
  for (const f of stockFiles) {
    for (const m of f.code.matchAll(new RegExp(`\\.${x}\\s*=(?!=)`, 'g'))) {
      const rhs = splitTop(f.code.slice(m.index + m[0].length).trimStart(), '\n')[0] || '';
      out.push({ at: `${f.file}:${lineAt(f.code, m.index)}`, rhs: rhs.trim() });
    }
    for (const m of f.code.matchAll(/\bbackend\s*\{/g)) {
      const open = m.index + m[0].length - 1, close = closeOf(f.code, open);
      if (close === -1) continue;
      for (const el of splitTop(f.code.slice(open + 1, close), ',')) {
        const kv = new RegExp(`^${x}\\s*:(?!=)([\\s\\S]*)$`).exec(el);
        if (kv) out.push({ at: `${f.file}:${lineAt(f.code, open)}`, rhs: kv[1].trim() });
      }
    }
  }
  return out;
}

// Field x enables its gate in the stock build only when a stock assignment
// gives it a value the gate provably accepts: a never-nil value where the
// gate reads b.x != nil, true where it reads b.x as a boolean. nil and false
// leave it unset. Any other assigned value, or a gate read the resolver cannot
// evaluate, is a problem (exit 2), never coverage.
function gateFieldEnabled(x, texts, stockFiles, problem) {
  const reads = gateReads(texts, x);
  let enabled = false;
  for (const a of gateAssignments(stockFiles, x)) {
    const v = assignedValue(a.rhs);
    if (v === 'nil' || v === 'false') continue;
    const proven = reads.size > 0 && [...reads].every((k) => (k === 'nonnil' && v === 'nonnil') || (k === 'bool' && v === 'true'));
    if (proven) enabled = true;
    else problem(`${a.at}: cannot prove that b.${x} = ${a.rhs.slice(0, 60)} enables a gate that reads it as ${[...reads].join(', ') || 'nothing'}`);
  }
  return enabled;
}

// An anchor "edge/go/x.go:12" + text holds when the text occurs in that
// file's code (comments removed) and the file is in the stock build. The line
// number is for the reader; only the file and the text are checked.
function anchorHolds(go, a, { tiers = ['stock'] } = {}) {
  const file = String((a && a.at) || '').replace(/:\d+$/, '');
  const src = go.sources.find((s) => s.file === file);
  return Boolean(src && tiers.includes(src.tier) && a.text && src.code.includes(a.text));
}

// Items the check cannot match by name: an OPTIONS http-in without a Go
// registration, and a publisher whose topic is set at run time. Only these may
// be covered through the list's counterparts.
const anchorable = (it) => (it.family === 'http' && it.key.startsWith('OPTIONS ')) || (it.family === 'mqtt' && !it.key);

// One element of a []route literal: a struct literal, or a call to a package
// function that returns one.
function routeOf(el, routeFields, ctx, env = {}) {
  let s = el.trim();
  const call = /^(\w+)\s*\(/.exec(s);
  if (call && ctx.pkg.funcs.has(call[1])) {
    const fn = ctx.pkg.funcs.get(call[1]);
    const args = callArgs(s, call[0].length - 1) || [];
    const sig = /^func\s+\w+\s*\(([^)]*)\)/.exec(fn.body);
    const params = sig ? sig[1].split(',').map((p) => p.trim().split(/\s+/)[0]).filter(Boolean) : [];
    const bound = {};
    params.forEach((p, i) => { bound[p] = evalStr(args[i], ctx, env); });
    // The composite literal after the function's own opening brace (the
    // signature "... ) route {" is not one).
    const bodyOpen = fn.body.indexOf('{', sig ? sig[0].length : 0);
    const re = /\broute\s*\{/g;
    re.lastIndex = bodyOpen + 1;
    const lit = re.exec(fn.body);
    if (bodyOpen === -1 || !lit) return null;
    const open = fn.body.indexOf('{', lit.index);
    return routeOf(fn.body.slice(open, closeOf(fn.body, open) + 1), routeFields, ctx, bound);
  }
  const v = structValue(s, routeFields, ctx, env);
  if (!v || v.method == null || !v.$segments) return null;
  const seg = /^split\s*\(([\s\S]*)\)$/.exec(v.$segments.trim());
  const pattern = seg && evalStr(seg[1], ctx, env);
  return pattern == null ? null : { method: v.method, pattern };
}

// ---- Compare -------------------------------------------------------------

// timersMap: edge/harness/timers.json; a Go timer named there fires the
// inject it maps to, any other Go timer the inject of the same id. traces:
// the list's traces (once and manual injects, MQTT consumers).
// counterparts: the list's anchors for the anchorable items, by item id.
function compare(node, go, timersMap = {}, traces = {}, counterparts = {}) {
  const target = (name) => (timersMap[name] && timersMap[name]['node-red']) || name;
  const byKey = (list, keyOf) => { const m = new Map(); for (const x of list) { const k = keyOf(x); if (!m.has(k)) m.set(k, []); m.get(k).push(x); } return m; };
  const http = { stock: byKey(go.http.filter((x) => x.tier === 'stock'), (x) => x.key), test: byKey(go.http.filter((x) => x.tier === 'test'), (x) => x.key) };
  const timers = { stock: byKey(go.timers.filter((x) => x.tier === 'stock'), (x) => target(x.name)), test: byKey(go.timers.filter((x) => x.tier === 'test'), (x) => target(x.name)) };
  const topics = new Set(go.subscribe.map((s) => `in ${s.topic}`).concat(go.publish.map((t) => `out ${t}`)));
  const observed = node.items.map((it) => {
    let status, goAt = [];
    if (it.family === 'http' || it.family === 'timer') {
      const t = it.family === 'http' ? http : timers;
      if (t.stock.has(it.key)) { status = 'covered'; goAt = t.stock.get(it.key); }
      else if (t.test.has(it.key)) { status = 'test-only'; goAt = t.test.get(it.key); }
      else status = 'absent';
    } else if (!it.key) status = 'dynamic';
    else status = topics.has(it.key) ? 'covered' : 'absent';
    const c = counterparts[it.id];
    if (c && anchorable(it) && ['absent', 'dynamic'].includes(status) && Array.isArray(c.go) && c.go.length && c.go.every((a) => anchorHolds(go, a))) {
      status = 'covered';
      goAt = c.go;
    }
    return { ...it, status, go: goAt.map((g) => (g.via ? `${g.at} (${g.via})` : g.at)) };
  });
  // Traced sources: one item per effect; an untraced source is one item. A
  // consumer's effects need the stock Go subscription to its topic as well.
  const subscribed = new Set(go.subscribe.map((s) => s.topic));
  for (const t of node.traced) {
    const base = { family: t.family, kind: t.kind, nodes: [t.node], tab: t.tab, source: t.source };
    const trace = traces[t.node];
    if (!trace || !Array.isArray(trace.effects)) { observed.push({ ...base, id: `${t.family} #${t.node}`, key: null, status: 'untraced', go: [] }); continue; }
    const topicOk = t.family !== 'mqtt-in' || subscribed.has(t.topic);
    for (const e of trace.effects) {
      const anchors = Array.isArray(e.go) ? e.go : [];
      const ok = topicOk && anchors.length > 0 && anchors.every((a) => anchorHolds(go, a));
      observed.push({ ...base, id: `${t.family} #${t.node} ${e.key}`, key: e.key, effect: e.effect, status: ok ? 'covered' : 'absent', go: ok ? anchors.map((a) => a.at) : [] });
    }
  }
  const nodeHttp = new Set(node.items.filter((i) => i.family === 'http').map((i) => i.key));
  const nodeTimers = new Set(node.items.filter((i) => i.family === 'timer').map((i) => i.key));
  const goOnly = [
    ...[...http.stock.keys()].filter((k) => !nodeHttp.has(k)).map((k) => `http ${k} (${http.stock.get(k).map((g) => g.at).join(', ')})`),
    ...[...timers.stock.entries()].filter(([k]) => !nodeTimers.has(k)).map(([k, v]) => {
      const t = node.traced.find((x) => x.node === k);
      return `timer ${v.map((g) => g.name).join(', ')} → inject ${k}, ${t ? `a ${t.kind} inject (compared through its trace)` : 'not a live inject'} (${v.map((g) => g.at).join(', ')})`;
    }),
  ];
  return { observed, goOnly };
}

// ---- Ratchet -------------------------------------------------------------

const SCHEMA = 'osi-node-inventory-gaps/2';
const CATEGORIES = ['missing', 'test-only', 'unresolved', 'hold'];
// Categories the list may give for what the check observes.
const ALLOWED = { 'test-only': ['test-only', 'hold'], absent: ['missing', 'unresolved', 'hold'], dynamic: ['unresolved', 'hold'], untraced: ['unresolved', 'hold'] };

function checkGapsDoc(doc) {
  const failures = [];
  if (!doc || doc.schema !== SCHEMA) failures.push(`known-gaps list: schema is ${JSON.stringify(doc && doc.schema)}, expected ${SCHEMA}`);
  if (!doc || !Number.isInteger(doc.version) || doc.version < 1) failures.push('known-gaps list: version must be a positive integer');
  if (!doc || !Array.isArray(doc.gaps)) { failures.push('known-gaps list: gaps is not an array'); return failures; }
  const ids = new Set();
  for (const [i, g] of doc.gaps.entries()) {
    const where = `known gap ${g && g.id ? g.id : '#' + i}`;
    if (!g || !g.id) { failures.push(`${where}: no id`); continue; }
    if (ids.has(g.id)) failures.push(`${where}: duplicate id`);
    ids.add(g.id);
    if (!CATEGORIES.includes(g.category)) failures.push(`${where}: category ${JSON.stringify(g.category)} is not one of ${CATEGORIES.join('|')}`);
    if (!g.reason || String(g.reason).trim().length < 10) failures.push(`${where}: no specific reason`);
    if (!g.source) failures.push(`${where}: no source location`);
    if (g.category === 'hold' && !(g.hold && doc.holds && doc.holds[g.hold])) failures.push(`${where}: category hold needs "hold" naming an entry of holds (got ${JSON.stringify(g.hold)})`);
    if (g.category !== 'hold' && g.hold) failures.push(`${where}: names hold ${g.hold} but its category is ${g.category}`);
  }
  return failures;
}

// The traces must describe the pinned flows: a live once or manual inject or
// MQTT consumer, effects with distinct keys, each on a node its source reaches
// by wires, and anchors that name a file and a text.
function checkTraces(node, doc) {
  const failures = [];
  const traces = (doc && doc.traces) || {};
  const sources = new Map(node.traced.map((t) => [t.node, t]));
  for (const [id, trace] of Object.entries(traces)) {
    if (id.startsWith('_')) continue;
    const t = sources.get(id);
    if (!t) { failures.push(`trace ${id}: not a live once or manual inject or MQTT consumer in the pinned flows; remove or fix it`); continue; }
    if (trace.family !== t.family) failures.push(`trace ${id}: family ${JSON.stringify(trace.family)}, but the pinned flows have a ${t.family} (${t.kind})`);
    if (!Array.isArray(trace.effects) || !trace.effects.length) { failures.push(`trace ${id}: no effects`); continue; }
    const reach = node.downstream(id), keys = new Set();
    for (const e of trace.effects) {
      const where = `trace ${id} effect ${e && e.key}`;
      if (!e || !/^[a-z0-9-]+$/.test(String(e.key || ''))) { failures.push(`trace ${id}: effect key ${JSON.stringify(e && e.key)} is not lower-case words joined by "-"`); continue; }
      if (keys.has(e.key)) failures.push(`${where}: duplicate key`);
      keys.add(e.key);
      if (!e.effect || String(e.effect).trim().length < 10) failures.push(`${where}: no effect description`);
      if (!reach.has(e.node)) failures.push(`${where}: node ${JSON.stringify(e.node)} is not wired downstream of ${id} in the pinned flows`);
      if (!Array.isArray(e.go)) failures.push(`${where}: go must be a list of anchors (empty when Go has none)`);
      else for (const a of e.go) if (!a || !/^edge\/go\/\S+\.go:\d+$/.test(String(a.at || '')) || !a.text) failures.push(`${where}: anchor ${JSON.stringify(a)} needs at "edge/go/<file>.go:<line>" and a text`);
    }
  }
  return failures;
}

// A counterpart must name a live anchorable item of the pinned flows, its node,
// the effect and at least one anchor. An anchor that stops holding turns the
// item back into a gap, which the ratchet then reports as new.
function checkCounterparts(node, doc) {
  const failures = [];
  const items = new Map(node.items.map((i) => [i.id, i]));
  for (const [id, c] of Object.entries((doc && doc.counterparts) || {})) {
    if (id.startsWith('_')) continue;
    const where = `counterpart ${id}`, it = items.get(id);
    if (!it) { failures.push(`${where}: not a live item of the pinned flows; remove or fix it`); continue; }
    if (!anchorable(it)) { failures.push(`${where}: only an OPTIONS http-in or a publisher without a static topic may have one`); continue; }
    if (!c || !it.nodes.includes(c.node)) failures.push(`${where}: node ${JSON.stringify(c && c.node)}, but the pinned flows have it on ${it.nodes.join(', ')}`);
    if (!c || !c.effect || String(c.effect).trim().length < 10) failures.push(`${where}: no effect description`);
    if (!c || !Array.isArray(c.go) || !c.go.length) failures.push(`${where}: needs at least one anchor; an item without one is a gap`);
    else for (const a of c.go) if (!a || !/^edge\/go\/\S+\.go:\d+$/.test(String(a.at || '')) || !a.text) failures.push(`${where}: anchor ${JSON.stringify(a)} needs at "edge/go/<file>.go:<line>" and a text`);
  }
  return failures;
}

// #790: the removed method/path pairs stay unreachable. No live http-in of
// the pinned flows and no Go route of any build (stock or harness) may serve
// one; a violation names the hold.
function checkRemoved(node, go, doc) {
  const r = doc && doc.removed;
  if (!r || !Array.isArray(r.pairs) || !r.pairs.length) return ['known-gaps list: removed.pairs is missing'];
  const failures = [];
  if (!(r.hold && doc.holds && doc.holds[r.hold])) failures.push(`known-gaps list: removed.hold ${JSON.stringify(r.hold)} is not an entry of holds`);
  for (const p of r.pairs) {
    const method = String(p.method || '').toUpperCase();
    const label = `hold violation (${r.hold}): ${method} ${p.path}, removed by ${String(r.commit || '').slice(0, 8)}`;
    for (const n of node.liveHttp) if (n.method === method && pathMatches(n.url, p.path)) failures.push(`${label}, is reachable in the pinned flows through http in ${n.id} (${n.method} ${n.url})`);
    for (const g of go.http) if (String(g.method).toUpperCase() === method && pathMatches(g.pattern, p.path)) failures.push(`${label}, matches the ${g.tier} Go route ${g.method} ${g.pattern} at ${g.at}`);
  }
  return failures;
}

// Findings: Go code the inventory carries without a gap (dead or diverging
// code). Each states what makes it true; when that stops being true the entry
// is stale and must go. Release mode refuses any open finding.
function checkFindings(go, doc, { release = false } = {}) {
  const failures = [];
  for (const f of (doc && doc.findings) || []) {
    const where = `finding ${f && f.id}`;
    if (!f || !f.id || !f.at || !f.reason || String(f.reason).trim().length < 10) { failures.push(`${where}: needs id, at and a specific reason`); continue; }
    const broken = [];
    for (const a of f.present || []) if (!anchorHolds(go, a, { tiers: ['stock', 'test'] })) broken.push(`${a.at} no longer has ${JSON.stringify(a.text)}`);
    for (const a of f.absent || []) if (anchorHolds(go, a, { tiers: ['stock', 'test'] })) broken.push(`${a.at} now has ${JSON.stringify(a.text)}`);
    for (const [sym, want] of Object.entries(f.refs || {})) {
      const re = new RegExp(`\\b${sym}\\b`, 'g');
      const n = go.sources.reduce((sum, s) => sum + (s.code.match(re) || []).length, 0);
      if (n !== want) broken.push(`${sym} occurs ${n} time(s) in non-test Go code, not ${want}`);
    }
    if (!(f.present || []).length) broken.push('no present anchor states it');
    if (broken.length) failures.push(`stale finding: ${f.id} no longer holds (${broken.join('; ')}); update or remove it`);
    else if (release) failures.push(`release: open finding ${f.id} (${f.action || f.reason})`);
  }
  return failures;
}

// observed: compare().observed. Default mode: the gaps must be exactly the
// listed ones. Release mode also refuses every gap that is not a named hold.
function ratchet(observed, doc, { release = false } = {}) {
  const failures = checkGapsDoc(doc);
  const known = new Map((doc && Array.isArray(doc.gaps) ? doc.gaps : []).filter((g) => g && g.id).map((g) => [g.id, g]));
  const gaps = observed.filter((o) => o.status !== 'covered');
  const byId = new Map(observed.map((o) => [o.id, o]));
  for (const o of gaps) {
    const k = known.get(o.id);
    if (!k) { failures.push(`new gap, not in the known-gaps list: ${o.id} [${o.status}] at ${o.source} (${o.tab})`); continue; }
    if (!(ALLOWED[o.status] || []).includes(k.category)) failures.push(`${o.id}: listed as ${k.category}, but the check observes ${o.status}${o.go.length ? ' (' + o.go.join('; ') + ')' : ''}`);
    if (k.node && !o.nodes.includes(k.node)) failures.push(`${o.id}: listed for node ${k.node}, but the pinned flows have it on ${o.nodes.join(', ')}`);
  }
  for (const k of known.values()) {
    const o = byId.get(k.id);
    if (!o) failures.push(`stale entry: ${k.id} is no longer observed (not in the pinned flows, or no longer traced); remove it from the known-gaps list`);
    else if (o.status === 'covered' && k.category === 'hold') failures.push(`hold violation (${k.hold}): ${k.id} is held, but production Go now serves it at ${o.go.join('; ')}`);
    else if (o.status === 'covered') failures.push(`stale entry: ${k.id} is now covered by ${o.go.join('; ')}; remove it from the known-gaps list`);
  }
  if (release) {
    for (const o of gaps) {
      const k = known.get(o.id);
      if (!k || k.category !== 'hold') failures.push(`release: ${o.id} is ${k ? k.category : 'unlisted'}; release mode permits named holds only`);
    }
  }
  return { failures, gaps };
}

// Everything the CLI and the tests check, in one call.
function evaluate(node, go, doc, timersMap = {}, { release = false } = {}) {
  const { observed, goOnly } = compare(node, go, timersMap, (doc && doc.traces) || {}, (doc && doc.counterparts) || {});
  const r = ratchet(observed, doc, { release });
  const failures = [...checkCounts(doc, node.counts), ...checkTraces(node, doc), ...checkCounterparts(node, doc), ...r.failures, ...checkRemoved(node, go, doc), ...checkFindings(go, doc, { release })];
  return { observed, goOnly, gaps: r.gaps, failures };
}

// The packet must be exactly the pinned Node-RED reference: no fallback.
// referencePin: the text of edge/reference.pin, when the caller has it.
function checkPins(doc, { flowsBuf, nodeRef, referencePin }) {
  const pin = doc && doc.pins && doc.pins.node;
  const failures = [];
  if (!pin) return ['known-gaps list: pins.node is missing'];
  if (referencePin != null && String(referencePin).trim() !== pin.commit) failures.push(`edge/reference.pin is ${String(referencePin).trim()}, but the list is pinned to ${pin.commit}`);
  if (!/^[0-9a-f]{40}$/.test(String(nodeRef || ''))) failures.push(`--node-ref ${JSON.stringify(nodeRef)} is not a full 40-hex commit id`);
  else if (nodeRef !== pin.commit) failures.push(`--node-ref ${nodeRef} is not the pinned reference ${pin.commit}`);
  if (!flowsBuf) failures.push('no flows.json in the packet');
  else {
    if (sha256(flowsBuf) !== pin.sha256) failures.push(`packet flows.json sha256 ${sha256(flowsBuf)} is not the pinned ${pin.sha256}`);
    if (gitBlobId(flowsBuf) !== pin.blob) failures.push(`packet flows.json git blob ${gitBlobId(flowsBuf)} is not the pinned ${pin.blob} (${pin.commit}:${pin.path})`);
  }
  return failures;
}

function checkCounts(doc, counts) {
  const want = (doc && doc.pins && doc.pins.node && doc.pins.node.counts) || {};
  return Object.keys(want).filter((k) => want[k] !== counts[k]).map((k) => `count ${k}: extracted ${counts[k]}, pinned ${want[k]} (extraction changed)`);
}

module.exports = {
  sha256, gitBlobId, normPath, httpKey, pathMatches, extractNode, extractGo, anchorHolds, compare, ratchet, evaluate,
  checkGapsDoc, checkTraces, checkCounterparts, checkRemoved, checkFindings, checkPins, checkCounts,
  evalConstraint, tierOf, splitTop, gateReads, assignedValue, SCHEMA, CATEGORIES, ALLOWED,
  // Shared with edge/harness/lib/dispatch-scan.js (registration arguments).
  closeOf, packageIndex, evalStr, callEnvs, callArgs,
};
