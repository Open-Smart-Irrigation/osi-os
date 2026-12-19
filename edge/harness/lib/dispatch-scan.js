'use strict';
// Static scan of the Go port for the dispatch inventory
// (edge/contracts/dispatch-inventory.json): which entry points exist, which
// effect sinks exist, and which effects each entry point can reach through a
// name-based call graph. Pure functions over file text; the caller supplies
// the files, so tests run on in-memory fixtures.
//
// The call graph over-approximates where it cannot tell: an entry that may
// reach a sink must have an inventory row; a false reach costs one row, a
// missed reach costs a silent boundary. A selector x.name resolves by the
// static type of x when the scan can read it (a receiver, a parameter, a
// typed var or composite literal, a struct field of one of those): to that
// type's method, or to nothing when name is a struct field (a field read, or
// a call through a func-typed field, whose closure belongs to the function
// that built it). Otherwise it resolves by name to every method the call may
// reach; an unexported name only within its own package, as Go allows. Those
// name-only edges are reported (ambiguous) so a reach through one can be
// read for what it is. A call on a value of type *T for a T of another
// package is no edge, as a call to that package's functions is not: T is
// concrete (Go cannot call a method through a pointer to an interface), so
// the method is the other package's code.

// Replace comments with spaces, keeping newlines and string contents, so line
// numbers survive and commented-out code does not count.
function stripGoComments(text) {
  let out = '', i = 0;
  const n = text.length;
  while (i < n) {
    const c = text[i], d = text[i + 1];
    if (c === '/' && d === '/') {
      while (i < n && text[i] !== '\n') { out += ' '; i++; }
    } else if (c === '/' && d === '*') {
      out += '  '; i += 2;
      while (i < n && !(text[i] === '*' && text[i + 1] === '/')) { out += text[i] === '\n' ? '\n' : ' '; i++; }
      if (i < n) { out += '  '; i += 2; }
    } else if (c === '"' || c === '\'') {
      out += c; i++;
      while (i < n && text[i] !== c && text[i] !== '\n') {
        if (text[i] === '\\') { out += text[i++]; }
        if (i < n) out += text[i++];
      }
      if (i < n) out += text[i++];
    } else if (c === '`') {
      out += c; i++;
      while (i < n && text[i] !== '`') out += text[i++];
      if (i < n) out += text[i++];
    } else { out += c; i++; }
  }
  return out;
}

const FUNC_RE = /^func\s+(?:\(\s*(?:(\w+)\s+)?\*?\s*(\w+)(?:\[[^\]]*\])?\s*\)\s*)?(\w+)\s*[([]/;

// Import names of one file: alias or last path element -> import path.
function parseImports(code) {
  const out = new Map();
  const add = (alias, p) => { const name = alias || p.split('/').pop(); if (name !== '_' && name !== '.') out.set(name, p); };
  for (const m of code.matchAll(/^import\s+(?:(\w+)\s+)?"([^"]+)"/gm)) add(m[1], m[2]);
  for (const g of code.matchAll(/^import\s*\(([\s\S]*?)^\)/gm)) {
    for (const m of g[1].matchAll(/^\s*(?:(\w+|_|\.)\s+)?"([^"]+)"/gm)) add(m[1], m[2]);
  }
  return out;
}

// Functions of one Go file. gofmt puts the closing brace of a top-level
// function at column 0, which is what the body scan relies on.
function parseGoFile(file, text) {
  const code = stripGoComments(text);
  const lines = code.split('\n');
  const pkg = (/^package\s+(\w+)/m.exec(code) || [])[1] || '';
  const funcs = [];
  for (let i = 0; i < lines.length; i++) {
    const m = FUNC_RE.exec(lines[i]);
    if (!m) continue;
    let end = i;
    if (!/\{\s*$/.test(lines[i]) || /\{\s*\}\s*$/.test(lines[i])) {
      // One-line body, or a signature that continues: find the column-0 brace.
      if (/\{.*\}\s*$/.test(lines[i])) end = i;
      else { end = i + 1; while (end < lines.length && lines[end] !== '}') end++; }
    } else { end = i + 1; while (end < lines.length && lines[end] !== '}') end++; }
    funcs.push({ file, pkg, recv: m[2] || null, recvVar: m[1] || null, name: m[3], line: i + 1, endLine: end + 1, body: lines.slice(i, end + 1).join('\n') });
    i = end;
  }
  return { file, pkg, code, funcs };
}

// ---- Sinks ---------------------------------------------------------------

// ChirpStack requests by their request type: DeviceService writes, and the
// tenant, application, device-profile and gateway writes of first-boot
// provisioning (provision). Reads are not effects; every other request type
// must be classified here, or the scan fails so the new call gets a sink
// class.
const CHIRPSTACK_EFFECTS = {
  EnqueueDeviceQueueItemRequest: 'enqueue',
  FlushDeviceQueueRequest: 'flush',
  CreateDeviceRequest: 'device-create',
  CreateDeviceKeysRequest: 'device-keys',
  UpdateDeviceKeysRequest: 'device-keys',
  UpdateDeviceRequest: 'device-update',
  DeleteDeviceRequest: 'device-delete',
  CreateTenantRequest: 'provision',
  CreateApplicationRequest: 'provision',
  CreateDeviceProfileRequest: 'provision',
  UpdateDeviceProfileRequest: 'provision',
  CreateGatewayRequest: 'provision',
};
const CHIRPSTACK_READ = /^(Get|List)\w*Request$/;

// Effects the static scan proves. Other effect names in the inventory
// (valve-state, actuator-log, ...) are descriptive and not cross-checked.
const SINK_EFFECTS = ['enqueue', 'flush', 'device-create', 'device-keys', 'device-update', 'device-delete', 'provision',
  'cloud-mqtt', 'local-mqtt', 'outbox', 'history', 'hold-file', 'file-write', 'reboot'];

// The one reboot site: scheduleReboot arms the guarded executor with
// time.AfterFunc (reboot.go). The scan follows neither the timer nor the func
// field the executor is bound to, so the arming call is the sink, matched
// exactly and nowhere else. TestRebootExecutorSingleSite pins the rest: only
// reboot.go names or runs /sbin/reboot, and main.go binds the executor once.
const REBOOT_SITE = { file: 'edge/go/cmd/osi-edge/reboot.go', func: 'scheduleReboot',
  re: /\btime\.AfterFunc\s*\(\s*rebootDelay\s*,\s*b\.systemReboot\s*\)/g };

// Effects with no Go sink today. A hit means Go started doing something
// Node-RED's boundary list has no row for. local-mqtt left the list with the
// SDI-12 Identify downlink (sdi12-identify-mqtt-out, QoS 0, not retained).
const EXPECTED_ABSENT = ['hold-file'];

// Exec sites that write UCI configuration (/etc/config), per package. Each
// pattern must match in the stock source, or the scan fails as stale.
const UCI_WRITE_SITES = [
  ['main', /\bf\.uci\(\s*(?:"-q",\s*)?"(set|delete|commit)"/g],
  ['provision', /\brun\(\s*ctx,[^\n]*?"(batch|commit)"/g],
];

// Tables whose triggers write sync_outbox (effect outbox) or
// sync_history_dirty_keys (effect history), from the seed schema.
function triggerTables(schemaSql) {
  const out = { outbox: {}, history: {} };
  const re = /CREATE\s+TRIGGER\s+(?:IF\s+NOT\s+EXISTS\s+)?(\w+)\s+(?:BEFORE|AFTER|INSTEAD\s+OF)?\s*(INSERT|UPDATE|DELETE)(?:\s+OF\s+[\w\s,]+?)?\s+ON\s+(\w+)([\s\S]*?)\bEND\s*;/gi;
  let m;
  while ((m = re.exec(schemaSql))) {
    const [, name, event, table, body] = m;
    const add = (kind) => { ((out[kind][table.toLowerCase()] ||= {})[event.toUpperCase()] ||= []).push(name); };
    if (/INSERT\s+(?:OR\s+\w+\s+)?INTO\s+sync_outbox\b/i.test(body)) add('outbox');
    if (/INSERT\s+(?:OR\s+\w+\s+)?INTO\s+sync_history_dirty_keys\b/i.test(body)) add('history');
  }
  return out;
}

const lineOf = (text, index) => text.slice(0, index).split('\n').length;

// node-inventory requires this module, so its bracket helpers load on use.
const splitTop = (text, sep) => require('./node-inventory').splitTop(text, sep);
const closeOf = (text, open) => require('./node-inventory').closeOf(text, open);

// Sink sites inside one function body: [{effect, sink, line}].
function sinksIn(fn, tables, problems) {
  const hits = [];
  const add = (effect, sink, index) => hits.push({ effect, sink, line: fn.line + lineOf(fn.body, index) - 1 });
  const body = fn.body;
  let m;
  const reqRe = /\bapi\.(\w+Request)\s*\{/g;
  while ((m = reqRe.exec(body))) {
    if (CHIRPSTACK_READ.test(m[1])) continue;
    const effect = CHIRPSTACK_EFFECTS[m[1]];
    if (effect) add(effect, 'chirpstack ' + m[1], m.index);
    else problems.push(`${fn.file}:${fn.line + lineOf(body, m.index) - 1}: unclassified ChirpStack request api.${m[1]}; add it to CHIRPSTACK_EFFECTS in edge/harness/lib/dispatch-scan.js`);
  }
  if (fn.pkg !== 'cloudmqtt') {
    const pubRe = /\.cloud\.Publish(?:Await)?\s*\(/g;
    while ((m = pubRe.exec(body))) add('cloud-mqtt', 'cloud publish', m.index);
    const startRe = /\bcloudmqtt\.Start\s*\(/g;
    while ((m = startRe.exec(body))) add('cloud-mqtt', 'cloud connect', m.index);
  }
  if (fn.pkg === 'ingest' || fn.pkg === 'main') {
    const localRe = /\b(?:c|client|mqtt)\.Publish\s*\(/g;
    while ((m = localRe.exec(body))) add('local-mqtt', 'local publish', m.index);
  }
  const fileRe = /\bos\.(WriteFile|Create|CreateTemp|OpenFile|Rename|Remove|RemoveAll|Mkdir|MkdirAll|Symlink|Link|Chmod|Truncate)\s*\(/g;
  while ((m = fileRe.exec(body))) {
    const around = body.slice(Math.max(0, m.index - 200), m.index + 200);
    const hold = /osi-recovery|\.lock\b|repair-hold|writer-hold/.test(around);
    add(hold ? 'hold-file' : 'file-write', 'os.' + m[1], m.index);
  }
  // UCI configuration writes, by their exec site only: the account MQTT keys
  // (fileAccountIO.writeConfig: set, delete, commit) and first-boot
  // provisioning (provision.LocalUCI: batch of set lines, commit). Reads
  // (get, show, revert of the private delta) are not sinks, and no other
  // exec is classified.
  for (const [pkg, re] of UCI_WRITE_SITES) {
    if (fn.pkg !== pkg) continue;
    re.lastIndex = 0;
    while ((m = re.exec(body))) add('file-write', 'uci ' + m[1], m.index);
  }
  if (fn.pkg === 'main') {
    REBOOT_SITE.re.lastIndex = 0;
    while ((m = REBOOT_SITE.re.exec(body))) add('reboot', 'time.AfterFunc(rebootDelay, b.systemReboot)', m.index);
  }
  // SQL: whole-body matching, since statements span lines.
  const sqlRe = /\b(INSERT\s+(?:OR\s+\w+\s+)?INTO|REPLACE\s+INTO|UPDATE(?:\s+OR\s+\w+)?|DELETE\s+FROM)\s+["`]?(\w+)\b/gi;
  while ((m = sqlRe.exec(body))) {
    const verb = m[1].toUpperCase(), table = m[2].toLowerCase();
    if (verb.startsWith('UPDATE') && !/^\s*SET\b/i.test(body.slice(m.index + m[0].length, m.index + m[0].length + 40).replace(/^["`]/, ''))) continue;
    if (table === 'sync_outbox') { if (!verb.startsWith('DELETE') && !verb.startsWith('UPDATE')) add('outbox', 'INSERT INTO sync_outbox', m.index); continue; }
    const events = verb.startsWith('INSERT') || verb.startsWith('REPLACE') ? ['INSERT'] : verb.startsWith('UPDATE') ? ['UPDATE'] : ['DELETE'];
    if (verb.startsWith('INSERT') && /\bON\s+CONFLICT\b[^;`]*\bDO\s+UPDATE\b/i.test(body.slice(m.index, m.index + 2000).split(/`/)[0])) events.push('UPDATE');
    if (verb.startsWith('REPLACE') || /OR\s+REPLACE/i.test(verb)) events.push('DELETE');
    for (const kind of ['outbox', 'history']) {
      const t = tables[kind][table];
      if (!t) continue;
      const names = events.flatMap((e) => t[e] || []);
      if (names.length) add(kind, `${verb.replace(/\s+/g, ' ')} ${table} (trigger ${names[0]}${names.length > 1 ? ' +' + (names.length - 1) : ''})`, m.index);
    }
  }
  return hits;
}

// ---- Package declarations and types ---------------------------------------

const BUILTIN_TYPES = new Set(['string', 'int', 'int8', 'int16', 'int32', 'int64', 'uint', 'uint8', 'uint16', 'uint32', 'uint64', 'uintptr',
  'byte', 'rune', 'bool', 'float32', 'float64', 'complex64', 'complex128', 'error', 'any']);

// Source with string literals blanked, so text inside them is not code.
const blankStrings = (code) => code.replace(/"(?:[^"\\\n]|\\.)*"|'(?:[^'\\\n]|\\.)*'|`[^`]*`/g, (s) => s.replace(/[^\n]/g, ' '));

// Top-level var and const declarations of one file, one per declaration (a
// group yields one per entry): {names, line, endLine, body, type}. A function
// that names one reaches what its initializer does, so a package-level SQL
// string or table of function values is walked through its users.
function packageDecls(f) {
  const lines = f.code.split('\n');
  const out = [];
  const declOf = (names, start, end, text) => out.push({ names, line: start + 1, endLine: end, body: lines.slice(start, end).join('\n'), typeText: text });
  for (let i = 0; i < lines.length; i++) {
    let m;
    if (/^(?:var|const)\s*\(\s*$/.test(lines[i])) {
      let j = i + 1, cur = null;
      for (; j < lines.length && !/^\)/.test(lines[j]); j++) {
        if ((m = /^\t(\w+(?:\s*,\s*\w+)*)(.*)$/.exec(lines[j]))) {
          if (cur) declOf(cur.names, cur.start, j, cur.rest);
          cur = { names: m[1].split(',').map((x) => x.trim()), start: j, rest: m[2] };
        }
      }
      if (cur) declOf(cur.names, cur.start, j, cur.rest);
      i = j;
    } else if ((m = /^(?:var|const)\s+(\w+(?:\s*,\s*\w+)*)(.*)$/.exec(lines[i]))) {
      let j = i + 1;
      while (j < lines.length && (lines[j] === '' || /^\s/.test(lines[j]))) j++;
      if (j < lines.length && /^[)}\]]/.test(lines[j])) j++;
      while (j - 1 > i && lines[j - 1] === '') j--;
      declOf(m[1].split(',').map((x) => x.trim()), i, j, m[2]);
      i = j - 1;
    }
  }
  return out;
}

// Struct and interface types of one file: name -> {kind, fields, embedded}.
// fields maps a field name to its type text (embedded fields included, by
// their type name).
function parseTypes(f) {
  const raw = f.code.split('\n');
  // Flatten "type ( ... )" groups into single declarations.
  const lines = [];
  for (let i = 0; i < raw.length; i++) {
    if (/^type\s*\(\s*$/.test(raw[i])) {
      for (i++; i < raw.length && !/^\)/.test(raw[i]); i++) lines.push(/^\t\w/.test(raw[i]) ? 'type ' + raw[i].slice(1) : raw[i].replace(/^\t/, ''));
    } else lines.push(raw[i]);
  }
  const code = lines.join('\n');
  const out = new Map();
  for (const m of code.matchAll(/^type\s+(\w+)(?:\[[^\]\n]*\])?\s+(=\s*)?(struct|interface)?\s*(\{)?/gm)) {
    const [, name, , kind] = m;
    if (!kind || !m[4]) {
      const line = code.slice(m.index).split('\n')[0];
      out.set(name, { kind: 'other', fields: new Map(), embedded: [], underlying: line.replace(/^type\s+\w+(?:\[[^\]]*\])?\s+(?:=\s*)?/, '') });
      continue;
    }
    const open = m.index + m[0].length - 1;
    const close = closeOf(code, open);
    const inner = close === -1 ? '' : code.slice(open + 1, close);
    const t = { kind, fields: new Map(), embedded: [] };
    for (const seg of splitTop(inner.replace(/\n/g, ';'), ';')) {
      const s = seg.replace(/\s*`[^`]*`\s*$/, '').replace(/\s*"[^"]*"\s*$/, '').trim();
      if (!s) continue;
      let d;
      if (kind === 'interface') { if ((d = /^(\w+)\s*\(/.exec(s))) t.fields.set(d[1], null); continue; }
      if ((d = /^\*?\s*((?:\w+\.)?(\w+))(?:\[[^\]]*\])?$/.exec(s))) { t.embedded.push(d[1]); t.fields.set(d[2], d[1]); continue; }
      if ((d = /^(\w+(?:\s*,\s*\w+)*)\s+([\s\S]+)$/.exec(s))) for (const n of d[1].split(',')) t.fields.set(n.trim(), d[2].trim());
    }
    out.set(name, t);
  }
  return out;
}

// ---- Call graph ----------------------------------------------------------

const GO_KEYWORDS = new Set(['if', 'for', 'switch', 'return', 'func', 'go', 'defer', 'select', 'case', 'range', 'make', 'len', 'cap', 'append', 'new', 'panic', 'recover', 'copy', 'delete', 'close', 'string', 'int', 'byte', 'error', 'bool', 'float64', 'int64', 'uint32', 'any', 'min', 'max', 'clear', 'print', 'println',
  'var', 'const', 'type', 'struct', 'interface', 'map', 'chan', 'else', 'default', 'break', 'continue', 'goto', 'fallthrough', 'nil', 'true', 'false', 'iota']);

const exported = (name) => /^[A-Z]/.test(name);
const fnLabel = (x) => `${x.recv ? '(' + x.recv + ').' : ''}${x.name}`;

// The Go module root: an import path below the module names a directory
// below it.
const GO_ROOT = 'edge/go';

function buildGraph(parsed, module) {
  // Import path -> scanned package name. An import names one of ours only
  // when the rest of its path (after the module path, from go.mod when known,
  // else after its first element) is exactly a scanned directory below
  // edge/go, so an outside package that shares a directory name never
  // resolves to ours.
  const dirPkg = new Map(parsed.map((f) => [f.file.replace(/\/[^/]*$/, ''), f.pkg]));
  const importPkg = (p) => {
    let rel;
    if (module) {
      if (!p.startsWith(module + '/')) return null;
      rel = p.slice(module.length + 1);
    } else rel = p.replace(/^[^/]+\//, '');
    return dirPkg.has(GO_ROOT + '/' + rel) ? dirPkg.get(GO_ROOT + '/' + rel) : null;
  };
  const funcs = [];
  const plainByPkg = {}, methods = {}, methodsByType = {}, declsByPkg = {}, types = {}, pkgVars = {};
  for (const f of parsed) {
    const imports = parseImports(f.code);
    for (const fn of f.funcs) {
      fn.imports = imports;
      funcs.push(fn);
      if (fn.recv) {
        (methods[fn.name] ||= []).push(fn);
        ((methodsByType[`${fn.pkg}.${fn.recv}`] ||= {})[fn.name] ||= []).push(fn);
      } else ((plainByPkg[fn.pkg] ||= {})[fn.name] ||= []).push(fn);
    }
    for (const [name, t] of parseTypes(f)) types[`${f.pkg}.${name}`] = { ...t, pkg: f.pkg, imports };
    for (const d of packageDecls(f)) {
      const node = { file: f.file, pkg: f.pkg, recv: null, name: d.names[0], decl: true, line: d.line, endLine: d.endLine, body: d.body, header: 0, imports };
      funcs.push(node);
      for (const n of d.names) ((declsByPkg[f.pkg] ||= {})[n] ||= []).push(node);
      if (d.names.length === 1) {
        const tm = /^\s+(\*?[\w.]+)\s*$/.exec(d.typeText) || /^\s*(?:\s[\w.*]+)?\s*=\s*&?([\w.]+)\s*\{/.exec(d.typeText);
        if (tm) pkgVars[`${f.pkg}.${d.names[0]}`] = { text: tm[1], pkg: f.pkg, imports };
      }
    }
  }
  const pkgNames = new Set(parsed.map((f) => f.pkg));

  // A type text, read in the package and imports of the file that wrote it.
  const tt = (text, pkg, imports) => (text && text.trim() ? { text: text.trim(), pkg, imports } : null);
  // A type text as {pkg, name} (a scanned type), {ext: true, ptr} or null.
  // ptr marks *ext.T: Go has no method calls through a pointer to an
  // interface, so ext.T is then a concrete type of the other package.
  function typeRef(text, pkg, imports) {
    if (!text) return null;
    const ptr = /^\*/.test(text.trim());
    const t = text.trim().replace(/^\*+\s*/, '').replace(/\[[^\]]*\]$/, '');
    let m;
    if ((m = /^(\w+)$/.exec(t))) return BUILTIN_TYPES.has(t) ? null : { pkg, name: t };
    if ((m = /^(\w+)\.(\w+)$/.exec(t))) {
      if (!imports || !imports.has(m[1])) return null;
      const p = importPkg(imports.get(m[1]));
      return p ? { pkg: p, name: m[2] } : { ext: true, ptr, name: t };
    }
    return null;
  }
  const refOf = (t) => (t ? typeRef(t.text, t.pkg, t.imports) : null);
  const declared = (ref) => ref && (ref.ext || types[`${ref.pkg}.${ref.name}`] || methodsByType[`${ref.pkg}.${ref.name}`]);
  // Element type of a slice, array or map type (named ones included).
  function elemOf(t, depth = 0) {
    if (!t || depth > 4) return null;
    const s = t.text.replace(/^\*+\s*/, '');
    let m;
    if ((m = /^\[\d*\]([\s\S]+)$/.exec(s))) return tt(m[1], t.pkg, t.imports);
    if (s.startsWith('map[')) { const c = closeOf(s, 3); return c === -1 ? null : tt(s.slice(c + 1), t.pkg, t.imports); }
    const r = typeRef(s, t.pkg, t.imports);
    const d = r && !r.ext && types[`${r.pkg}.${r.name}`];
    return d && d.kind === 'other' ? elemOf(tt(d.underlying, d.pkg, d.imports), depth + 1) : null;
  }
  // What name is on a value of type ref: {kind: 'method', fns}, {kind:
  // 'field', t} or null when the scan cannot tell (an interface, an
  // external type, a promotion through an external embedded type).
  function member(ref, name, seen = new Set()) {
    if (!ref || ref.ext) return null;
    const key = `${ref.pkg}.${ref.name}`;
    if (seen.has(key)) return null;
    seen.add(key);
    const ms = methodsByType[key] && methodsByType[key][name];
    if (ms) return { kind: 'method', fns: ms };
    const t = types[key];
    if (!t || t.kind !== 'struct') return null;
    if (t.fields.has(name)) return { kind: 'field', t: tt(t.fields.get(name), t.pkg, t.imports) };
    for (const e of t.embedded) {
      const r = member(typeRef(e, t.pkg, t.imports), name, seen);
      if (r) return r;
    }
    return null;
  }
  const walkFields = (t, fields) => {
    for (const f of fields) {
      const r = member(refOf(t), f);
      if (!r || r.kind !== 'field') return null;
      t = r.t;
    }
    return t;
  };

  // The parameter list and the text after it of a func declaration, literal
  // or type that starts at text[at] ("func").
  function signature(text, at = 0) {
    let i = at + 4;
    const ws = () => { while (i < text.length && /\s/.test(text[i])) i++; };
    const name = () => { const nm = /^\w+/.exec(text.slice(i, i + 200)); if (nm) { i += nm[0].length; ws(); if (text[i] === '[') { i = closeOf(text, i) + 1; ws(); } } return nm; };
    ws();
    let open;
    if (text[i] === '(') {
      const c1 = closeOf(text, i);
      if (c1 === -1) return null;
      open = i;
      i = c1 + 1; ws();
      const save = i;
      const nm = name();
      if (nm && text[i] === '(' && !GO_KEYWORDS.has(nm[0])) open = i; else i = save;
    } else {
      if (!name() || text[i] !== '(') return null;
      open = i;
    }
    const close = closeOf(text, open);
    if (close === -1) return null;
    return { params: text.slice(open + 1, close), rest: text.slice(close + 1) };
  }
  // name/type pairs of a parameter or result list ("a, b T" shares T).
  function fieldList(list) {
    const parts = splitTop(list, ',').map((p) => p.trim()).filter(Boolean);
    const named = parts.some((p) => /^\w+\s+\S/.test(p));
    const out = [];
    let carry = null;
    for (const p of parts.reverse()) {
      const m = /^(\w+)\s+(\.\.\.)?([\s\S]+)$/.exec(p);
      if (named && m) { carry = (m[2] ? '[]' : '') + m[3]; out.unshift({ name: m[1], text: carry }); }
      else if (named) out.unshift({ name: p, text: carry });
      else out.unshift({ name: null, text: p.replace(/^\.\.\./, '[]') });
    }
    return out;
  }
  // Result types of a func signature text.
  function resultsOf(text, pkg, imports) {
    const sig = text && signature(text, text.indexOf('func'));
    if (!sig) return [];
    let r = sig.rest.trim();
    if (r.startsWith('(')) { const c = closeOf(r, 0); return c === -1 ? [] : fieldList(r.slice(1, c)).map((x) => tt(x.text, pkg, imports)); }
    r = r.replace(/\{[\s\S]*$/, '').trim();
    return r ? [tt(r, pkg, imports)] : [];
  }
  const resultsOfFn = (x) => resultsOf(blankStrings(x.body).replace(/\{[\s\S]*$/, '{'), x.pkg, x.imports);

  // Declared names of one function (receiver, parameters of it and of its
  // closures, var, := and range declarations), each with every binding seen.
  function bindingsOf(fn) {
    if (fn.bindings) return fn.bindings;
    const code = blankStrings(fn.body);
    const b = new Map();
    const bind = (name, v) => { if (name !== '_') (b.get(name) || b.set(name, []).get(name)).push(v); };
    if (fn.recvVar && fn.recv) bind(fn.recvVar, { t: tt(fn.recv, fn.pkg, fn.imports) });
    for (const m of code.matchAll(/\bfunc\b/g)) {
      const sig = signature(code, m.index);
      if (sig) for (const p of fieldList(sig.params)) if (p.name) bind(p.name, { t: tt(p.text, fn.pkg, fn.imports) });
    }
    for (const m of code.matchAll(/\bvar\s+(\w+)\s+([^=\n;]+?)\s*(?=[=\n;])/g)) bind(m[1], { t: tt(m[2], fn.pkg, fn.imports) });
    for (const m of code.matchAll(/\bvar\s+(\w+)\s*=\s*([^\n;]*)/g)) bind(m[1], rhsBinding(m[2], fn, 0));
    for (const m of code.matchAll(/(?<![\w.])((?:\w+\s*,\s*)*\w+)\s*:=\s*([^\n;]*)/g)) {
      const names = m[1].split(',').map((x) => x.trim());
      const rng = /^range\s+([\w.]+)\s*\{?\s*$/.exec(m[2].trim());
      if (/^range\b/.test(m[2].trim())) names.forEach((n, i) => bind(n, i === 1 && rng ? { range: rng[1] } : {}));
      else names.forEach((n, i) => bind(n, rhsBinding(m[2], fn, names.length === 1 ? 0 : i, names.length > 1)));
    }
    fn.bindings = b;
    return b;
  }
  function rhsBinding(rhs, fn, pos, multi = false) {
    let m;
    rhs = rhs.trim();
    if (!multi && (m = /^&?\s*([\w.]+)\s*\{/.exec(rhs))) return declared(typeRef(m[1], fn.pkg, fn.imports)) ? { t: tt(m[1], fn.pkg, fn.imports) } : {};
    if (!multi && (m = /^((?:\[\d*\]|map\[[\w.*]+\])\*?[\w.]+)\s*\{/.exec(rhs))) return { t: tt(m[1], fn.pkg, fn.imports) };
    if (!multi && (m = /^new\(\s*([\w.]+)\s*\)/.exec(rhs))) return { t: tt(m[1], fn.pkg, fn.imports) };
    if (!multi && (m = /^&?\s*(\w+(?:\.\w+)*)\s*$/.exec(rhs))) return { chain: m[1].split('.') };
    if ((m = /^&?\s*(\w+(?:\.\w+)*)\s*\(/.exec(rhs))) return { call: m[1], pos };
    return {};
  }
  // The type text of a chain a.b.c in fn, through locals and package vars.
  function chainType(fn, chain, depth, self) {
    const [root, ...fields] = chain;
    if (root === self) return null;
    const tb = typeOf(fn, root, depth + 1);
    if (tb.bound) return walkFields(tb.t, fields);
    if (fn.imports && fn.imports.has(root) && fields.length) {
      const p = importPkg(fn.imports.get(root));
      const v = p && pkgVars[`${p}.${fields[0]}`];
      return v ? walkFields(v, fields.slice(1)) : null;
    }
    const v = pkgVars[`${fn.pkg}.${root}`];
    return v ? walkFields(v, fields) : null;
  }
  // Result types of a call to expr (a function, a method, a func-typed value
  // or a conversion).
  function callResults(fn, expr, depth) {
    const parts = expr.split('.');
    const last = parts[parts.length - 1];
    if (parts.length === 1) {
      const tb = typeOf(fn, last, depth + 1);
      if (tb.bound) return tb.t && /^func\b/.test(tb.t.text) ? resultsOf(tb.t.text, tb.t.pkg, tb.t.imports) : [];
      const f = (plainByPkg[fn.pkg] || {})[last];
      if (f && f.length === 1) return resultsOfFn(f[0]);
      return declared(typeRef(last, fn.pkg, fn.imports)) ? [tt(last, fn.pkg, fn.imports)] : [];
    }
    const [root] = parts;
    if (!typeOf(fn, root, depth + 1).bound && fn.imports && fn.imports.has(root) && parts.length === 2) {
      const p = importPkg(fn.imports.get(root));
      if (!p) return [];
      const f = (plainByPkg[p] || {})[last];
      if (f && f.length === 1) return resultsOfFn(f[0]);
      return types[`${p}.${last}`] ? [tt(last, p, new Map())] : [];
    }
    const recv = chainType(fn, parts.slice(0, -1), depth);
    const r = member(refOf(recv), last);
    if (r && r.kind === 'method' && r.fns.length === 1) return resultsOfFn(r.fns[0]);
    if (r && r.kind === 'field' && r.t && /^func\b/.test(r.t.text)) return resultsOf(r.t.text, r.t.pkg, r.t.imports);
    return [];
  }
  // {bound, t}: whether fn (or a function it is a closure of) declares the
  // name, and its type text when every declaration agrees on one.
  function typeOf(fn, name, depth = 0) {
    if (depth > 8) return { bound: true, t: null };
    const b = bindingsOf(fn).get(name);
    if (!b) return fn.outer ? typeOf(fn.outer, name, depth + 1) : { bound: false, t: null };
    let t = null;
    for (const v of b) {
      let r = v.t || null;
      if (v.chain) r = chainType(fn, v.chain, depth, name);
      else if (v.call) r = callResults(fn, v.call, depth)[v.pos] || null;
      else if (v.range) r = elemOf(chainType(fn, v.range.split('.'), depth, name));
      if (!r) return { bound: true, t: null };
      if (t) {
        const a = refOf(t), c = refOf(r);
        if (a && c ? a.pkg !== c.pkg || a.name !== c.name || a.ext !== c.ext : t.text !== r.text) return { bound: true, t: null };
      }
      t = r;
    }
    return { bound: true, t };
  }

  const ambiguous = [];
  // Calls a package-level initializer makes run once, at package start, not
  // when a function reads the variable: they belong to the startup entry.
  const initCalls = new Map();
  function calleesOf(fn) {
    const out = new Map();
    const code = blankStrings(fn.body);
    const header = fn.header != null ? fn.header : /^[^{]*/.exec(code)[0].length;
    // In a package declaration, the bodies of function literals run when
    // called; everything else in the initializer runs at package start.
    const literals = [];
    if (fn.decl) {
      for (const m of code.matchAll(/\bfunc\b\s*\(/g)) {
        const close = closeOf(code, m.index + m[0].length - 1);
        const open = close === -1 ? -1 : code.indexOf('{', close);
        if (open !== -1) literals.push([open, closeOf(code, open)]);
      }
      fn.literalLines = literals.map(([a, b]) => [fn.line + lineOf(code, a) - 1, fn.line + lineOf(code, b) - 1]);
    }
    let atNow = 0;
    const add = (t, kind) => {
      if (fn.decl && /^\s*\(/.test(code.slice(atNow).replace(/^[A-Za-z_]\w*/, '')) && !literals.some(([s, e]) => atNow > s && atNow < e)) { initCalls.set(t, fn); return; }
      if (t !== fn && !(out.has(t) && out.get(t) !== 'name')) out.set(t, kind);
    };
    const nameOnly = (name, at) => {
      const cands = (methods[name] || []).filter((t) => exported(name) || t.pkg === fn.pkg);
      cands.forEach((t) => add(t, 'name'));
      if (cands.length) ambiguous.push({ at: `${fn.file}:${fn.line + lineOf(fn.body, at) - 1}`, from: fnLabel(fn), name, candidates: cands.map(fnLabel) });
    };
    const resolveOn = (ref, name, at) => {
      // A method of a concrete type of another package runs that package's
      // code, as a call to one of its functions does (no edge either).
      if (ref && ref.ext && ref.ptr) return;
      const r = member(ref, name);
      if (r && r.kind === 'method') r.fns.forEach((t) => add(t, 'typed'));
      else if (!r) nameOnly(name, at);
      // A field: a read, or a call through a func-typed field. No edge.
    };
    const back = (k) => { while (k >= 0 && /\s/.test(code[k])) k--; return k; };
    for (const m of code.slice(header).matchAll(/(?<![\w])[A-Za-z_]\w*/g)) {
      const at = header + m.index, name = m[0];
      atNow = at;
      if ((fn.cut || []).some(([s, e]) => at >= s && at < e)) continue; // a registered handler's own text
      const k = back(at - 1);
      if (code[k] !== '.') {
        // A plain name: a package function, or a package declaration that
        // holds function values or SQL.
        if (GO_KEYWORDS.has(name)) continue;
        if (/^\s*:(?!=)/.test(code.slice(at + name.length, at + name.length + 3))) continue; // field key or label
        if (typeOf(fn, name).bound) continue;
        ((plainByPkg[fn.pkg] || {})[name] || []).forEach((t) => add(t, 'pkg'));
        ((declsByPkg[fn.pkg] || {})[name] || []).forEach((t) => add(t, 'pkg'));
        continue;
      }
      // A selector: read the qualifier chain back from the dot.
      const chain = [];
      let q = back(k - 1), rootUnknown = false, rootRef = null;
      for (;;) {
        if (/\w/.test(code[q] || '')) {
          let s = q;
          while (s > 0 && /\w/.test(code[s - 1])) s--;
          chain.unshift(code.slice(s, q + 1));
          const d = back(s - 1);
          if (code[d] === '.') { q = back(d - 1); continue; }
          break;
        }
        if (code[q] === ')') {
          // (*T).m or (T).m, a method expression or a type assertion.
          let depth = 0, o = q;
          for (; o >= 0; o--) { if (code[o] === ')') depth++; else if (code[o] === '(' && --depth === 0) break; }
          const inner = /^\s*\*?\s*(\w+(?:\.\w+)?)\s*$/.exec(code.slice(o + 1, q));
          const before = code[back(o - 1)] || '';
          if (inner && !/[\w)\]]/.test(before)) {
            const tb = /\./.test(inner[1]) ? { bound: false } : typeOf(fn, inner[1]);
            rootRef = tb.bound ? tb.t : tt(inner[1], fn.pkg, fn.imports);
            if (!declared(refOf(rootRef))) rootRef = null;
          }
        }
        rootUnknown = true;
        break;
      }
      if (rootUnknown) {
        if (rootRef) resolveOn(refOf(walkFields(rootRef, chain)), name, at);
        else nameOnly(name, at);
        continue;
      }
      const [root, ...fields] = chain;
      const tb = typeOf(fn, root);
      if (tb.bound) {
        const ref = refOf(walkFields(tb.t, fields));
        if (ref) resolveOn(ref, name, at); else nameOnly(name, at);
      } else if (fn.imports && fn.imports.has(root)) {
        const p = importPkg(fn.imports.get(root));
        if (!p) continue; // an external package: its functions are not ours
        if (!fields.length) {
          ((plainByPkg[p] || {})[name] || []).forEach((t) => add(t, 'pkg'));
          ((declsByPkg[p] || {})[name] || []).forEach((t) => add(t, 'pkg'));
          continue;
        }
        const v = pkgVars[`${p}.${fields[0]}`];
        const ref = v && refOf(walkFields(v, fields.slice(1)));
        if (ref) resolveOn(ref, name, at); else nameOnly(name, at);
      } else if (types[`${fn.pkg}.${root}`] || methodsByType[`${fn.pkg}.${root}`]) {
        resolveOn(refOf(walkFields(tt(root, fn.pkg, fn.imports), fields)), name, at);
      } else {
        const v = pkgVars[`${fn.pkg}.${root}`];
        const ref = v && refOf(walkFields(v, fields));
        if (ref) resolveOn(ref, name, at); else nameOnly(name, at);
      }
    }
    out.delete(fn);
    // Process entry functions are never callees: Go starts them.
    for (const t of [...out.keys()]) if (!t.recv && t.pkg === 'main' && ['main', 'init'].includes(t.name)) out.delete(t);
    return out;
  }
  const callees = new Map();
  for (const fn of funcs) callees.set(fn, calleesOf(fn));
  const main = funcs.find((x) => x.name === 'main' && x.pkg === 'main' && !x.recv && !x.decl);
  if (main && initCalls.size) {
    const node = { file: main.file, pkg: 'main', recv: null, name: '(package initializers)', synthetic: true, line: main.line, body: '' };
    callees.set(node, new Map([...initCalls.keys()].map((t) => [t, 'pkg'])));
    callees.get(main).set(node, 'pkg');
  }
  // A registration's handler that is not a method expression: a closure, a
  // method value or a handler factory call, walked as its own node.
  // The handler text is cut out of the enclosing function, whose walk must
  // not enter it.
  function synthetic(f, encl, text, index) {
    const bodyStart = f.code.split('\n').slice(0, encl.line - 1).join('\n').length + (encl.line > 1 ? 1 : 0);
    (encl.cut ||= []).push([index - bodyStart, index - bodyStart + text.length]);
    callees.set(encl, calleesOf(encl));
    const node = { file: f.file, pkg: f.pkg, recv: null, name: /^func\b/.test(text) ? 'func literal' : text.replace(/\s+/g, ' ').slice(0, 60), synthetic: true,
      line: lineOf(f.code, index), body: text, outer: encl, imports: encl.imports };
    node.header = /^func\b/.test(text) ? /^[^{]*/.exec(blankStrings(text))[0].length : 0;
    callees.set(node, calleesOf(node));
    return node;
  }
  return { funcs, plainByPkg, methods, methodsByType, callees, ambiguous, synthetic, pkgNames };
}

// ---- Entry points --------------------------------------------------------

// Registration calls. Their arguments may span lines, name constants and
// range-loop values (evaluated with node-inventory's string evaluator); the
// handler is a method expression, a closure, a method value or a factory call.
const REGISTER_CALL = /(?<![\w.])(register(?:WithCatch|Timer|CalendarTimer|Uplink)?)\s*\(|\.ingest\.(Handle(?:OnReceipt)?)\s*\(/g;
const REG_KIND = { register: 'http', registerWithCatch: 'http', registerTimer: 'timer', registerCalendarTimer: 'timer', registerUplink: 'uplink' };

function scanEntries(parsed, graph, files) {
  const NI = require('./node-inventory'); // lazy: node-inventory requires this module
  const pkgs = NI.packageIndex(parsed);
  const entries = [], problems = [];
  for (const f of parsed) {
    const ctx = { pkgs, pkg: pkgs.get(`${f.file.replace(/\/[^/]*$/, '')}#${f.pkg}`) };
    const lines = f.code.split('\n');
    for (const m of f.code.matchAll(REGISTER_CALL)) {
      const line = lineOf(f.code, m.index), at = `${f.file}:${line}`;
      const what = m[1] || `.ingest.${m[2]}`;
      if (/^func\s/.test(lines[line - 1])) continue;
      const encl = f.funcs.find((x) => line >= x.line && line <= x.endLine);
      if (encl && !encl.recv && /^register/.test(encl.name)) continue; // the helpers themselves
      const fail = (why) => problems.push(`${at}: registration call ${what}(...) ${why}; extend scanEntries in edge/harness/lib/dispatch-scan.js`);
      if (!encl) { fail('is outside a function'); continue; }
      const open = m.index + m[0].length - 1;
      const args = NI.callArgs(f.code, open);
      const kind = m[2] ? 'uplink' : REG_KIND[m[1]];
      const nameArgs = !args ? [] : kind === 'http' ? args.slice(0, 2) : args.slice(0, 1);
      const handlerArg = !args ? null : kind === 'http' ? args[2] : kind === 'timer' ? args[args.length - 1] : args[1];
      if (!handlerArg || nameArgs.length !== (kind === 'http' ? 2 : 1)) { fail('did not parse into an entry point'); continue; }
      const envs = NI.callEnvs(f, encl, m.index, ctx);
      if (!envs) { fail('sits in a range loop the scan cannot resolve'); continue; }
      let fn, recv = null, handler;
      const mx = /^\(\s*\*?\s*(\w+)\s*\)\s*\.\s*(\w+)$/.exec(handlerArg);
      if (mx) {
        const found = (graph.methodsByType[`${f.pkg}.${mx[1]}`] || {})[mx[2]] || [];
        if (found.length !== 1) { fail(`names handler (*${mx[1]}).${mx[2]}, which matches ${found.length} Go methods`); continue; }
        [fn] = found; recv = mx[1]; handler = mx[2];
      } else {
        fn = graph.synthetic(f, encl, handlerArg, f.code.indexOf(handlerArg, open));
        handler = fn.name;
      }
      for (const env of envs) {
        const parts = nameArgs.map((a) => NI.evalStr(a, ctx, env));
        if (parts.some((x) => x == null)) { fail(`names ${nameArgs.join(', ')}, which the scan cannot evaluate`); continue; }
        entries.push({ kind, name: parts.join(' '), handler, recv, registered: at, fn });
      }
    }
  }
  // Gated route tables that ServeHTTP consults through lookupIn. Whether a
  // table ships is node-inventory's gate analysis (extractGo): a table is
  // stock when stock code sets every backend field its gate reads. Each
  // literal element of a stock table is a route of its own; an element the
  // scan cannot read (a constructor call) stays inside ServeHTTP's walk. A
  // test-only table is taken out of ServeHTTP's walk and listed, so a reach
  // through it is never silent and never charged to the shipped dispatcher.
  const gated = [];
  const serveFn = graph.funcs.find((x) => !x.decl && x.name === 'ServeHTTP' && x.recv === 'backend');
  for (const t of serveFn ? NI.extractGo(files).tables : []) {
    const d = graph.funcs.find((x) => x.decl && x.name === t.table && x.file === serveFn.file.replace(/[^/]*$/, '') + x.file.replace(/^.*\//, ''));
    gated.push({ table: t.table, tier: t.tier, gate: t.gate, unset: t.unset });
    if (!d) { problems.push(`${t.at}: route table ${t.table} has no package declaration in ServeHTTP's package; extend scanEntries in edge/harness/lib/dispatch-scan.js`); continue; }
    if (t.tier !== 'stock') { graph.callees.get(serveFn).delete(d); continue; }
    const f = parsed.find((x) => x.file === d.file);
    const ctx = { pkgs, pkg: pkgs.get(`${f.file.replace(/\/[^/]*$/, '')}#${f.pkg}`) };
    const declAt = f.code.split('\n').slice(0, d.line - 1).join('\n').length + (d.line > 1 ? 1 : 0);
    const open = f.code.indexOf('{', f.code.indexOf('[]route', declAt));
    let from = open;
    for (const el of NI.splitTop(f.code.slice(open + 1, closeOf(f.code, open)), ',')) {
      const index = f.code.indexOf(el, from);
      from = index + el.length;
      if (!el.startsWith('{')) continue;
      const fields = {};
      for (const kv of NI.splitTop(el.slice(1, -1), ',')) { const m = /^(\w+)\s*:\s*([\s\S]*)$/.exec(kv); if (m) fields[m[1]] = m[2].trim(); }
      const at = `${f.file}:${lineOf(f.code, index)}`;
      const seg = /^split\(([\s\S]*)\)$/.exec(fields.segments || '');
      const method = NI.evalStr(fields.method, ctx), path = seg && NI.evalStr(seg[1], ctx);
      if (method == null || path == null || !fields.handler) { problems.push(`${at}: route table element in ${d.name} did not parse into an entry point; extend scanEntries in edge/harness/lib/dispatch-scan.js`); continue; }
      let fn, recv = null, handler;
      const mx = /^\(\s*\*?\s*(\w+)\s*\)\s*\.\s*(\w+)$/.exec(fields.handler);
      if (mx && ((graph.methodsByType[`${f.pkg}.${mx[1]}`] || {})[mx[2]] || []).length === 1) {
        [fn] = graph.methodsByType[`${f.pkg}.${mx[1]}`][mx[2]]; recv = mx[1]; handler = mx[2];
      } else {
        fn = graph.synthetic(f, d, fields.handler, f.code.indexOf(fields.handler, index));
        handler = fn.name;
      }
      entries.push({ kind: 'http', name: `${method} ${path}`, handler, recv, registered: at, fn, table: d.name });
    }
  }
  // The HTTP dispatcher itself (test hooks and anything served outside the
  // route tables). Route handlers are cut like every other entry's handler.
  const real = graph.funcs.filter((x) => !x.decl);
  const serve = real.find((x) => x.name === 'ServeHTTP' && x.recv === 'backend');
  if (serve) entries.push({ kind: 'http', name: 'ServeHTTP', handler: 'ServeHTTP', recv: 'backend', registered: `${serve.file}:${serve.line}`, fn: serve });
  const main = real.find((x) => x.name === 'main' && x.pkg === 'main' && !x.recv);
  if (main) entries.push({ kind: 'startup', name: 'main', handler: 'main', recv: null, registered: `${main.file}:${main.line}`, fn: main });
  return { entries, problems, gated };
}

// ---- Scan ----------------------------------------------------------------

// files: [{file, text}] (non-test Go under edge/go); schemaSql: seed schema text.
// Only the stock build is walked (node-inventory's tierOf): a file behind a
// build tag the shipped binary does not set, such as eventtrace, is listed in
// the result (unshipped) and not scanned.
// shared: Go functions ("name" or "(recv).name") that the inventory lists as
// shared boundaries. A walk from an entry point stops there and reports the
// shared entry instead; each shared function is scanned as its own entry.
function scan(files, schemaSql, shared = [], { canary = true, module = null } = {}) {
  const problems = [];
  const { tierOf } = require('./node-inventory');
  const goFiles = files.filter((f) => /\.go$/.test(f.file) && !/_test\.go$/.test(f.file));
  const unshipped = goFiles.filter((f) => tierOf(f.text, f.file) !== 'stock').map((f) => f.file);
  files = goFiles.filter((f) => !unshipped.includes(f.file));
  const parsed = files.map((f) => parseGoFile(f.file, f.text));
  const tables = triggerTables(schemaSql);
  const graph = buildGraph(parsed, module);
  const sinks = new Map();
  const sinkSites = [];
  // A package declaration carries its SQL text, which runs where a function
  // uses it, and the sinks inside its function literals. Any other sink in an
  // initializer runs at package start and stays unwalked, so the check below
  // reports it.
  const sinksOf = (fn) => {
    if (!sinks.has(fn)) {
      let hits = sinksIn(fn, tables, fn.synthetic ? [] : problems);
      if (fn.decl) hits = hits.filter((h) => /^(INSERT|UPDATE|DELETE|REPLACE)\b/.test(h.sink) || (fn.literalLines || []).some(([a, b]) => h.line >= a && h.line <= b));
      sinks.set(fn, hits);
    }
    return sinks.get(fn);
  };
  for (const fn of graph.funcs) sinksOf(fn).forEach((h) => sinkSites.push({ ...h, func: fn.name, file: fn.file }));
  const { entries, problems: regProblems, gated } = scanEntries(parsed, graph, files);
  const sharedFuncs = new Map();
  for (const spec of shared) {
    const m = /^(?:\((\w+)\)\.)?(\w+)$/.exec(spec);
    const found = m && graph.funcs.filter((f) => !f.decl && f.name === m[2] && (m[1] ? f.recv === m[1] : true));
    if (!found || found.length !== 1) { problems.push(`shared boundary ${spec} matches ${found ? found.length : 0} Go functions (need exactly 1)`); continue; }
    sharedFuncs.set(found[0], spec);
    entries.push({ kind: 'shared', name: spec, handler: found[0].name, recv: found[0].recv, registered: `${found[0].file}:${found[0].line}`, fn: found[0] });
  }
  const handlerSet = new Set(entries.map((e) => e.fn));
  for (const e of entries) {
    const start = e.fn;
    // A synthetic handler that only hands over to one function is reported
    // at that function.
    const direct = start.synthetic ? [...graph.callees.get(start)].filter(([, k]) => k !== 'name') : [];
    e.go = start.synthetic && direct.length === 1 && !sinksOf(start).length ? `${direct[0][0].file}:${direct[0][0].line}` : `${start.file}:${start.line}`;
    // BFS that does not enter another entry's handler (startup wires them all).
    const parent = new Map([[start, null]]);
    const queue = [start];
    const effects = {};
    const viaShared = {};
    const sites = [];
    const trail = (fn) => {
      const chain = [], nameOnly = [];
      for (let x = fn; x; x = parent.get(x) && parent.get(x).from) {
        chain.unshift(fnLabel(x));
        const p = parent.get(x);
        if (p && p.kind === 'name') nameOnly.unshift(`${fnLabel(p.from)} > ${fnLabel(x)}`);
      }
      return { chain, nameOnly };
    };
    while (queue.length) {
      const fn = queue.shift();
      if (sharedFuncs.has(fn) && fn !== start) {
        viaShared[sharedFuncs.get(fn)] ||= trail(fn).chain;
        continue;
      }
      for (const h of sinksOf(fn)) {
        const { chain, nameOnly } = trail(fn);
        const site = { effect: h.effect, sink: h.sink, at: `${fn.file}:${h.line}`, chain, nameOnly };
        sites.push(site);
        if (!effects[h.effect] || (effects[h.effect].nameOnly.length && !nameOnly.length)) effects[h.effect] = site;
      }
      for (const [next, kind] of graph.callees.get(fn) || []) {
        if (parent.has(next) || (handlerSet.has(next) && next !== start)) continue;
        parent.set(next, { from: fn, kind });
        queue.push(next);
      }
    }
    e.effects = effects;
    e.viaShared = viaShared;
    e.sites = sites;
  }
  problems.push(...regProblems);
  // Sinks outside any function body or package declaration would be
  // invisible to the walk.
  for (const f of parsed) {
    const whole = sinksIn({ file: f.file, pkg: f.pkg, line: 1, body: f.code }, tables, []);
    const walked = sinkSites.filter((x) => x.file === f.file).length;
    if (whole.length !== walked) problems.push(`${f.file}: ${whole.length} sink site(s) in the file but ${walked} inside function bodies and package declarations; a sink outside them is not walked`);
  }
  if (canary) {
    for (const [pkg, re] of UCI_WRITE_SITES) {
      if (!sinkSites.some((x) => x.sink.startsWith('uci ') && parsed.some((f) => f.file === x.file && f.pkg === pkg))) problems.push(`canary: UCI write pattern ${re} for package ${pkg} matched no Go site; the pattern in edge/harness/lib/dispatch-scan.js is probably stale`);
    }
  }
  const reboots = sinkSites.filter((s) => s.effect === 'reboot');
  const strayReboots = reboots.filter((s) => s.file !== REBOOT_SITE.file || s.func !== REBOOT_SITE.func);
  if (reboots.length > 1 || strayReboots.length) problems.push(`reboot: ${reboots.length} arming site(s) (${reboots.map((s) => s.file + ':' + s.line + ' ' + s.func).join(', ')}); only ${REBOOT_SITE.func} in ${REBOOT_SITE.file} may arm the reboot executor`);
  for (const effect of SINK_EFFECTS) {
    const n = sinkSites.filter((s) => s.effect === effect).length;
    if (EXPECTED_ABSENT.includes(effect)) {
      if (n) problems.push(`sink class ${effect} now has ${n} Go site(s) (${sinkSites.filter((s) => s.effect === effect).map((s) => s.file + ':' + s.line).join(', ')}); Node-RED's inventory has no row for it`);
    } else if (canary && !n) {
      problems.push(`canary: sink class ${effect} matched no Go site; the pattern in edge/harness/lib/dispatch-scan.js is probably stale`);
    }
  }
  return { entries, sinkSites, tables, problems, ambiguous: graph.ambiguous, gated, unshipped };
}

module.exports = { scan, stripGoComments, parseGoFile, parseImports, triggerTables, SINK_EFFECTS, EXPECTED_ABSENT, CHIRPSTACK_EFFECTS, UCI_WRITE_SITES };
