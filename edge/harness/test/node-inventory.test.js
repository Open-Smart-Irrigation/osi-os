'use strict';
// The Node-RED → Go inventory check: an in-memory baseline that passes, one
// negative fixture per family (a Go counterpart deleted), hold violations,
// findings, stale and mismatched entries, release mode, pins, and the
// committed list against the pinned flows and Go tree in this checkout. No
// test reads git, so a sealed archive without git metadata runs all of them.
const test = require('node:test'), assert = require('node:assert');
const fs = require('node:fs'), os = require('node:os'), path = require('node:path');
const inv = require('../lib/node-inventory');
const cli = require('../verify-node-inventory');

const ROOT = path.resolve(__dirname, '../../..');
const REF = '0123456789abcdef0123456789abcdef01234567';

// ---- Fixture -------------------------------------------------------------

const FLOWS = [
  { id: 'tab1', type: 'tab', label: 'Main' },
  { id: 'tab2', type: 'tab', label: 'Sim', disabled: true },
  { id: 'b-local', type: 'mqtt-broker', name: 'local', broker: 'localhost', port: '1883' },
  { id: 'h-get', type: 'http in', z: 'tab1', method: 'get', url: '/api/a' },
  { id: 'h-put', type: 'http in', z: 'tab1', method: 'put', url: '/api/b/:id' },
  { id: 'h-loop', type: 'http in', z: 'tab1', method: 'put', url: '/api/x/:deveui' },
  { id: 'h-gated', type: 'http in', z: 'tab1', method: 'post', url: '/api/g' },
  { id: 'h-missing', type: 'http in', z: 'tab1', method: 'post', url: '/api/m' },
  { id: 'h-held', type: 'http in', z: 'tab1', method: 'get', url: '/api/journal/z' },
  { id: 'h-opt', type: 'http in', z: 'tab1', method: 'options', url: '/api/*' },
  { id: 'h-off', type: 'http in', z: 'tab1', d: true, method: 'get', url: '/api/off' },
  { id: 'h-sim', type: 'http in', z: 'tab2', method: 'get', url: '/api/sim' },
  { id: 't-one', type: 'inject', z: 'tab1', repeat: '60', crontab: '', once: true },
  { id: 't-logical', type: 'inject', z: 'tab1', repeat: '', crontab: '0 2 * * *' },
  { id: 't-test', type: 'inject', z: 'tab1', repeat: '60', crontab: '' },
  { id: 't-boot', type: 'inject', z: 'tab1', repeat: '', crontab: '', once: true, wires: [['f-boot']] },
  { id: 't-manual', type: 'inject', z: 'tab1', repeat: '', crontab: '', once: false, wires: [['f-manual']] },
  { id: 't-sim', type: 'inject', z: 'tab2', repeat: '5', crontab: '' },
  { id: 'f-boot', type: 'function', z: 'tab1', wires: [] },
  { id: 'f-manual', type: 'function', z: 'tab1', wires: [] },
  { id: 'q-in', type: 'mqtt in', z: 'tab1', topic: 'application/+/device/+/event/up', broker: 'b-local', wires: [['f-kiwi']] },
  { id: 'q-in2', type: 'mqtt in', z: 'tab1', topic: 'application/+/device/+/event/up', broker: 'b-local', wires: [['f-other']] },
  { id: 'f-kiwi', type: 'function', z: 'tab1', wires: [['f-kiwi-sql']] },
  { id: 'f-kiwi-sql', type: 'function', z: 'tab1', wires: [] },
  { id: 'f-other', type: 'function', z: 'tab1', wires: [] },
  { id: 'q-out', type: 'mqtt out', z: 'tab1', topic: '', broker: 'b-local' },
  { id: 'q-out2', type: 'mqtt out', z: 'tab1', topic: 'devices/+/heartbeat', broker: 'b-local' },
];

const ROUTES_GO = `package main

const bPath = "/api/b"

const logicalName = "logical-timer"

type route struct {
	method   string
	segments []string
	handler  handlerFunc
	catch    conversionCatch
}

type flagT struct{ suffix, column string }

var flags = []flagT{
	{"/x", "x_enabled"},
}

var gatedRoutes = []route{
	{method: "POST", segments: split("/api/g"), handler: (*backend).g},
}

func register(method, pattern string, handler handlerFunc) {
	registerWithCatch(method, pattern, handler, nil)
}

func init() {
	register("GET", "/api/a", (*backend).a)
	// register("POST", "/api/m", (*backend).m)
	registerWithCatch("PUT", bPath+"/:id", (*backend).b, catchAll)
	for _, flag := range flags {
		register("PUT", "/api"+flag.suffix+"/:deveui",
			func(b *backend, w http.ResponseWriter, r *http.Request, p params, body httpbody.Body) {
				b.flag(w, r, p, body, flag)
			})
	}
	registerTimer("t-one", time.Minute, 0, (*backend).one)
	registerCalendarTimer(logicalName, next, (*backend).logical)
}

func (b *backend) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	rt, p, allow, malformed := lookup(r.Method, requestTargetPath(r))
	if rt == nil && allow == "" && b.gate != nil {
		rt, p, allow, malformed = lookupIn(gatedRoutes, r.Method, requestTargetPath(r))
	}
	_, _ = p, malformed
}

func boot(b *backend) {
	openStore("foreign_keys=ON")
}

func (b *backend) heartbeat(eui string) {
	b.cloud.Publish("devices/" + eui + "/heartbeat", 1, false, nil)
}
`;

const INGEST_GO = `package ingest

const Topic = "application/+/device/+/event/up"

func (s *Service) start(c mqtt.Client) {
	token := c.Subscribe(Topic, 1, nil)
	_ = token
}

func wire(s *Service) {
	s.Handle("kiwi", kiwi)
	s.Handle("other", other)
}
`;

const ROUTES = 'edge/go/cmd/osi-edge/routes.go';
const INGEST = 'edge/go/internal/ingest/ingest.go';
const CREDS = 'edge/go/internal/provision/creds.go';
const ENV = 'edge/go/cmd/osi-edge/env.go';

const GO = [
  { file: ROUTES, text: ROUTES_GO },
  { file: 'edge/go/cmd/osi-edge/trace.go', text: '//go:build eventtrace\n\npackage main\n\nfunc init() {\n\tregisterTimer("t-test", time.Minute, 0, (*backend).testTick)\n}\n' },
  { file: 'edge/go/cmd/osi-edge/extra_windows.go', text: 'package main\n\nfunc init() {\n\tregister("POST", "/api/m", (*backend).m)\n}\n' },
  { file: 'edge/go/cmd/osi-edge/gen.go', text: '//go:build ignore\n\npackage main\n\nfunc init() {\n\tregister("POST", "/api/m", (*backend).m)\n}\n' },
  { file: 'edge/go/cmd/osi-edge/routes_test.go', text: 'package main\n\nfunc init() {\n\tregister("POST", "/api/m", (*backend).m)\n}\n' },
  { file: INGEST, text: INGEST_GO },
  { file: CREDS, text: 'package provision\n\n// Mirrors the env list.\nvar deadKeys = map[string]bool{\n\t"A": true,\n}\n' },
  { file: ENV, text: 'package main\n\nvar envKeys = map[string]bool{\n\t"A": true,\n\t"B": true,\n}\n\nfunc protected(k string) bool { return envKeys[k] }\n' },
];

const TIMERS = { _comment: 'fixture', 'logical-timer': { 'node-red': 't-logical' } };

const COUNTS = {
  httpNodes: 9, httpPairs: 9, httpNonOptions: 8, httpLive: 7, httpLiveOptions: 1, httpLiveNonOptions: 6,
  injectNodes: 6, injectLive: 5, injectRecurring: 3, injectOnce: 1, injectManual: 1,
  mqttIn: 2, mqttInLive: 2, mqttOut: 2, mqttOutLive: 2,
};

const A = (at, text) => ({ at, text });
const TRACES = {
  't-boot': { family: 'inject', effects: [{ key: 'boot-arm', node: 'f-boot', effect: 'fixture: opens the store with foreign keys on', go: [A(`${ROUTES}:52`, 'openStore("foreign_keys=ON")')] }] },
  't-manual': { family: 'inject', effects: [{ key: 'run-now', node: 'f-manual', effect: 'fixture: runs the job now, editor only', go: [] }] },
  'q-in': { family: 'mqtt-in', effects: [{ key: 'kiwi-store', node: 'f-kiwi-sql', effect: 'fixture: stores Kiwi uplinks', go: [A(`${INGEST}:11`, 's.Handle("kiwi", kiwi)')] }] },
  'q-in2': { family: 'mqtt-in', effects: [{ key: 'other-store', node: 'f-other', effect: 'fixture: stores other uplinks', go: [A(`${INGEST}:12`, 's.Handle("other", other)')] }] },
};

const REMOVED = {
  hold: 'rul.0005', commit: 'abcdef0123456789abcdef0123456789abcdef01',
  pairs: [{ method: 'GET', path: '/api/history/workspaces', node: 'n1' }, { method: 'PUT', path: '/api/history/workspaces/:id', node: 'n2' }],
};

const FINDING = {
  id: 'dead-code provision.deadKeys', kind: 'dead-code', at: `${CREDS}:4`,
  reason: 'fixture: deadKeys mirrors envKeys without B and nothing reads it', action: 'sync or remove',
  present: [A(`${CREDS}:4`, 'var deadKeys = map[string]bool{'), A(`${ENV}:5`, '"B": true,')],
  absent: [A(`${CREDS}:4`, '"B"')],
  refs: { deadKeys: 1 },
};

const gap = (id, node, category, extra = {}) => ({ id, family: id.split(' ')[0], category, node, source: `flows.json#${node} (Main)`, reason: `fixture reason for ${id}`, ...extra });
const GAPS = [
  gap('http POST /api/g', 'h-gated', 'test-only'),
  gap('http POST /api/m', 'h-missing', 'missing'),
  gap('http GET /api/journal/z', 'h-held', 'hold', { hold: 'rul.0003' }),
  gap('http OPTIONS /api/*', 'h-opt', 'unresolved'),
  gap('timer t-test', 't-test', 'test-only'),
  gap('mqtt-out #q-out', 'q-out', 'unresolved'),
  gap('inject #t-manual run-now', 't-manual', 'missing'),
];
function gapsDoc(flows = FLOWS, gaps = GAPS, over = {}) {
  const buf = Buffer.from(JSON.stringify(flows));
  return {
    schema: inv.SCHEMA, version: 1,
    pins: { node: { commit: REF, path: 'flows.json', blob: inv.gitBlobId(buf), sha256: inv.sha256(buf), counts: COUNTS } },
    holds: { 'rul.0003': 'Field Journal hidden through 1.0', 'rul.0005': '#790 routes unreachable' },
    removed: REMOVED, traces: TRACES, findings: [FINDING], gaps,
    ...over,
  };
}

function run({ flows = FLOWS, go = GO, doc = gapsDoc(flows), timers = TIMERS, release = false } = {}) {
  const node = inv.extractNode(flows);
  const goInv = inv.extractGo(go);
  return { node, goInv, ...inv.evaluate(node, goInv, doc, timers, { release }) };
}

// Replace text in one fixture file; the text must be there, so a fixture edit
// can never silently do nothing.
function edit(files, file, from, to) {
  return files.map((f) => {
    if (f.file !== file) return f;
    assert.ok(f.text.includes(from), `fixture ${file} has no ${JSON.stringify(from)}`);
    return { ...f, text: f.text.replace(from, to) };
  });
}
const has = (failures, text) => failures.some((f) => f.includes(text));
const only = (r, text) => { assert.ok(has(r.failures, text), r.failures.join('\n')); };

// ---- Baseline ------------------------------------------------------------

test('baseline fixture: the observed gaps are exactly the listed ones', () => {
  const r = run();
  assert.deepStrictEqual(r.goInv.problems, []);
  assert.deepStrictEqual(r.failures, []);
  assert.deepStrictEqual(r.gaps.map((g) => g.id).sort(), GAPS.map((g) => g.id).sort());
});

test('extraction: disabled tabs and nodes, inject kinds, consumers one by one', () => {
  const r = run();
  assert.deepStrictEqual(r.node.counts, COUNTS);
  const st = Object.fromEntries(r.observed.map((o) => [o.id, o.status]));
  assert.deepStrictEqual(st, {
    'http GET /api/a': 'covered',
    'http PUT /api/b/:id': 'covered',
    'http PUT /api/x/:deveui': 'covered',
    'http POST /api/g': 'test-only',
    'http POST /api/m': 'absent',
    'http GET /api/journal/z': 'absent',
    'http OPTIONS /api/*': 'absent',
    'timer t-one': 'covered',
    'timer t-logical': 'covered',
    'timer t-test': 'test-only',
    'mqtt-out #q-out': 'dynamic',
    'mqtt-out devices/+/heartbeat': 'covered',
    'inject #t-boot boot-arm': 'covered',
    'inject #t-manual run-now': 'absent',
    'mqtt-in #q-in kiwi-store': 'covered',
    'mqtt-in #q-in2 other-store': 'covered',
  });
  assert.deepStrictEqual(r.node.disabled.tabs, ['Sim']);
  assert.deepStrictEqual(r.node.traced.map((t) => `${t.kind} ${t.node}`), ['once t-boot', 'manual t-manual', 'consumer q-in', 'consumer q-in2']);
});

test('path matching: parameters match any segment, a trailing * the rest', () => {
  assert.ok(inv.pathMatches('/api/history/:x', '/api/history/workspaces'));
  assert.ok(inv.pathMatches('/api/history/workspaces/:id', '/api/history/workspaces/7'));
  assert.ok(inv.pathMatches('/API/History/Workspaces/', '/api/history/workspaces'));
  assert.ok(inv.pathMatches('/api/*', '/api/history/workspaces'));
  assert.ok(!inv.pathMatches('/api/history/workspaces/:id', '/api/history/workspaces'));
  assert.ok(!inv.pathMatches('/api/history/cards/:id/data', '/api/history/cards/:id/advanced'));
});

// ---- One deleted Go counterpart per family -------------------------------

test('negative http: a deleted registration is a new gap', () => {
  only(run({ go: edit(GO, ROUTES, '\tregister("GET", "/api/a", (*backend).a)\n', '') }), 'new gap, not in the known-gaps list: http GET /api/a');
});

test('negative http: a deleted loop-registered route is a new gap', () => {
  only(run({ go: edit(GO, ROUTES, '\t{"/x", "x_enabled"},\n', '') }), 'new gap, not in the known-gaps list: http PUT /api/x/:deveui');
});

test('negative http: a deleted gated-table route no longer matches its test-only entry', () => {
  only(run({ go: edit(GO, ROUTES, '\t{method: "POST", segments: split("/api/g"), handler: (*backend).g},\n', '') }), 'http POST /api/g: listed as test-only, but the check observes absent');
});

test('negative recurring inject: a deleted timer registration is a new gap', () => {
  only(run({ go: edit(GO, ROUTES, '\tregisterTimer("t-one", time.Minute, 0, (*backend).one)\n', '') }), 'new gap, not in the known-gaps list: timer t-one');
});

test('negative recurring inject: a deleted timers.json mapping is a new gap', () => {
  only(run({ timers: { _comment: 'fixture' } }), 'new gap, not in the known-gaps list: timer t-logical');
});

test('negative once inject: a deleted Go anchor is a new gap', () => {
  only(run({ go: edit(GO, ROUTES, '\topenStore("foreign_keys=ON")\n', '') }), 'new gap, not in the known-gaps list: inject #t-boot boot-arm [absent]');
});

test('negative once inject: an anchor left only in a comment does not count', () => {
  only(run({ go: edit(GO, ROUTES, '\topenStore("foreign_keys=ON")\n', '\t// openStore("foreign_keys=ON")\n') }), 'new gap, not in the known-gaps list: inject #t-boot boot-arm');
});

test('negative manual inject: a deleted trace is an untraced new gap', () => {
  const { 't-manual': _drop, ...traces } = TRACES;
  const r = run({ doc: gapsDoc(FLOWS, GAPS, { traces }) });
  only(r, 'new gap, not in the known-gaps list: inject #t-manual [untraced]');
  only(r, 'stale entry: inject #t-manual run-now');
});

test('negative MQTT consumer: one deleted handler is a gap for that consumer only', () => {
  const r = run({ go: edit(GO, INGEST, '\ts.Handle("other", other)\n', '') });
  only(r, 'new gap, not in the known-gaps list: mqtt-in #q-in2 other-store');
  assert.strictEqual(r.observed.find((o) => o.id === 'mqtt-in #q-in kiwi-store').status, 'covered');
  assert.ok(!has(r.failures, 'q-in kiwi-store'), r.failures.join('\n'));
});

test('negative MQTT consumer: a deleted subscription is a gap for every consumer', () => {
  const r = run({ go: edit(GO, INGEST, '\ttoken := c.Subscribe(Topic, 1, nil)\n', '\ttoken := 0\n') });
  only(r, 'new gap, not in the known-gaps list: mqtt-in #q-in kiwi-store');
  only(r, 'new gap, not in the known-gaps list: mqtt-in #q-in2 other-store');
});

test('negative MQTT publisher: a deleted static publish is a new gap', () => {
  only(run({ go: edit(GO, ROUTES, '\tb.cloud.Publish("devices/" + eui + "/heartbeat", 1, false, nil)\n', '') }), 'new gap, not in the known-gaps list: mqtt-out devices/+/heartbeat');
});

// ---- Traces must describe the pinned flows -------------------------------

test('trace: an effect on a node not wired downstream fails', () => {
  const traces = { ...TRACES, 'q-in': { family: 'mqtt-in', effects: [{ ...TRACES['q-in'].effects[0], node: 'f-other' }] } };
  only(run({ doc: gapsDoc(FLOWS, GAPS, { traces }) }), 'trace q-in effect kiwi-store: node "f-other" is not wired downstream of q-in');
});

test('trace: a trace for a node that is not a traced source fails', () => {
  const traces = { ...TRACES, 't-one': { family: 'inject', effects: TRACES['t-boot'].effects } };
  only(run({ doc: gapsDoc(FLOWS, GAPS, { traces }) }), 'trace t-one: not a live once or manual inject or MQTT consumer');
});

// ---- Holds ---------------------------------------------------------------

test('hold violation: a held route that production Go serves', () => {
  const r = run({ go: edit(GO, ROUTES, '\tregister("GET", "/api/a", (*backend).a)\n', '\tregister("GET", "/api/a", (*backend).a)\n\tregister("GET", "/api/journal/z", (*backend).z)\n') });
  only(r, 'hold violation (rul.0003): http GET /api/journal/z is held, but production Go now serves it');
});

test('hold violation: a #790 pair registered again in stock Go', () => {
  const r = run({ go: edit(GO, ROUTES, '\tregister("GET", "/api/a", (*backend).a)\n', '\tregister("GET", "/api/a", (*backend).a)\n\tregister("GET", "/api/history/workspaces", (*backend).w)\n') });
  only(r, 'hold violation (rul.0005): GET /api/history/workspaces, removed by abcdef01, matches the stock Go route');
});

test('hold violation: a #790 pair in the harness build, or reached through a parameter', () => {
  const go = [...GO, { file: 'edge/go/cmd/osi-edge/held_eventtrace.go', text: '//go:build eventtrace\n\npackage main\n\nfunc init() {\n\tregister("PUT", "/api/history/workspaces/:wid", (*backend).w)\n\tregister("GET", "/api/history/:section", (*backend).s)\n}\n' }];
  const r = run({ go });
  only(r, 'hold violation (rul.0005): PUT /api/history/workspaces/:id, removed by abcdef01, matches the test Go route PUT /api/history/workspaces/:wid');
  only(r, 'hold violation (rul.0005): GET /api/history/workspaces, removed by abcdef01, matches the test Go route GET /api/history/:section');
});

test('hold violation: a #790 pair back in the pinned flows', () => {
  const flows = [...FLOWS, { id: 'h-back', type: 'http in', z: 'tab1', method: 'get', url: '/api/history/workspaces' }];
  const r = run({ flows });
  only(r, 'hold violation (rul.0005): GET /api/history/workspaces, removed by abcdef01, is reachable in the pinned flows through http in h-back');
});

test('holds: removed pairs need a named hold', () => {
  only(run({ doc: gapsDoc(FLOWS, GAPS, { removed: { ...REMOVED, hold: 'rul.9999' } }) }), 'removed.hold "rul.9999" is not an entry of holds');
  only(run({ doc: gapsDoc(FLOWS, GAPS, { removed: undefined }) }), 'removed.pairs is missing');
});

// ---- Findings ------------------------------------------------------------

test('finding: holds while the dead mirror is unused and diverges', () => {
  assert.deepStrictEqual(inv.checkFindings(run().goInv, gapsDoc()), []);
});

test('finding: a reader, a synced entry or a removal makes it stale', () => {
  const used = run({ go: edit(GO, CREDS, '}\n', '}\n\nfunc owned(k string) bool { return deadKeys[k] }\n') });
  only(used, 'stale finding: dead-code provision.deadKeys no longer holds (deadKeys occurs 2 time(s)');
  const synced = run({ go: edit(GO, CREDS, '\t"A": true,\n', '\t"A": true,\n\t"B": true,\n') });
  only(synced, `stale finding: dead-code provision.deadKeys no longer holds (${CREDS}:4 now has "\\"B\\""`);
  const removed = run({ go: edit(GO, CREDS, 'var deadKeys = map[string]bool{\n\t"A": true,\n}\n', '') });
  only(removed, `${CREDS}:4 no longer has`);
});

// ---- Stale and mismatched entries ----------------------------------------

test('stale: a listed gap that Go now covers fails until removed', () => {
  only(run({ go: edit(GO, ROUTES, '\t// register("POST", "/api/m", (*backend).m)\n', '\tregister("POST", "/api/m", (*backend).m)\n') }), 'stale entry: http POST /api/m is now covered');
});

test('stale: a listed gap no longer in the pinned flows fails until removed', () => {
  const flows = FLOWS.filter((n) => n.id !== 'h-missing');
  const doc = gapsDoc(flows, GAPS, { pins: { node: { ...gapsDoc(flows).pins.node, counts: { ...COUNTS, httpNodes: 8, httpPairs: 8, httpNonOptions: 7, httpLive: 6, httpLiveNonOptions: 5 } } } });
  const r = run({ flows, doc });
  only(r, 'stale entry: http POST /api/m is no longer observed');
  assert.ok(!has(r.failures, 'count '), r.failures.join('\n'));
});

const WIRE = 'edge/go/cmd/osi-edge/wire.go';
const wire = (files, body) => [...files, { file: WIRE, text: `package main\n\nfunc wire(b *backend) {\n${body}\n}\n` }];
const gStatus = (r) => r.observed.find((o) => o.id === 'http POST /api/g').status;
const BOOL_GATE = (files) => edit(files, ROUTES, 'b.gate != nil', 'b.gateOn');

test('stale: a gate provably enabled in stock code makes the gated route production', () => {
  for (const v of ['&gate{}', 'new(gate)', 'func(x int) bool {\n\t\treturn true\n\t}']) {
    const r = run({ go: wire(GO, `\tb.gate = ${v}`) });
    assert.deepStrictEqual(r.goInv.problems, [], v);
    assert.strictEqual(gStatus(r), 'covered', v);
    only(r, 'stale entry: http POST /api/g is now covered');
  }
  const lit = run({ go: wire(GO, '\t_ = &backend{db: db, gate: &gate{n: 1}}') });
  assert.deepStrictEqual(lit.goInv.problems, []);
  assert.strictEqual(gStatus(lit), 'covered');
  const on = run({ go: wire(BOOL_GATE(GO), '\tb.gateOn = true') });
  assert.deepStrictEqual(on.goInv.problems, []);
  assert.strictEqual(gStatus(on), 'covered');
});

test('gate: nil and false leave the field unset, so the route stays test-only', () => {
  for (const go of [wire(GO, '\tb.gate = nil'), wire(GO, '\t_ = &backend{db: db, gate: nil}'), wire(BOOL_GATE(GO), '\tb.gateOn = false'), wire(BOOL_GATE(GO), '\t_ = backend{gateOn: false}')]) {
    const r = run({ go });
    assert.deepStrictEqual(r.goInv.problems, []);
    assert.strictEqual(gStatus(r), 'test-only');
    assert.deepStrictEqual(r.failures, []);
  }
});

test('gate: an assigned value the resolver cannot prove is a problem (exit 2), not coverage', () => {
  const cases = [
    [wire(GO, '\tb.gate = newGate()'), 'b.gate = newGate()'],
    [wire(GO, '\tb.gate = func() *gate { return nil }()'), 'b.gate = func()'],
    [wire(GO, '\tb.gate = new(config).gate'), 'b.gate = new(config).gate'],
    [wire(GO, '\tb.gate = g'), 'b.gate = g'],
    [wire(GO, '\tb.gate = true'), 'b.gate = true'],
    [wire(BOOL_GATE(GO), '\tb.gateOn = cfg.enabled'), 'b.gateOn = cfg.enabled'],
    [wire(BOOL_GATE(GO), '\tb.gateOn = &gate{}'), 'b.gateOn = &gate{}'],
    [wire(edit(GO, ROUTES, 'b.gate != nil', 'b.gate.enabled()'), '\tb.gate = &gate{}'), 'reads it as other'],
    [wire(edit(GO, ROUTES, 'b.gate != nil', '!b.gate'), '\tb.gate = true'), 'reads it as other'],
  ];
  for (const [go, text] of cases) {
    const r = run({ go });
    assert.ok(r.goInv.problems.some((p) => p.includes(`${WIRE}:4: cannot prove`) && p.includes(text)), `${text}\n${r.goInv.problems.join('\n')}`);
    assert.strictEqual(gStatus(r), 'test-only', text);
  }
  assert.deepStrictEqual([...inv.gateReads(['b.a != nil && b.c && (b.d)', 'return b.e.f != nil || nil != b.g'], 'a')], ['nonnil']);
  for (const [x, want] of [['c', 'bool'], ['d', 'bool'], ['e', 'other'], ['g', 'other']]) assert.deepStrictEqual([...inv.gateReads(['b.a != nil && b.c && (b.d)', 'return b.e.f != nil || nil != b.g'], x)], [want], x);
  assert.deepStrictEqual(['nil', 'false', 'true', '&x.T{}', 'new(T)', 'make(chan int)', 'func() {}', 'newT()', 'v'].map(inv.assignedValue), ['nil', 'false', 'true', 'nonnil', 'nonnil', 'nonnil', 'nonnil', 'unknown', 'unknown']);
});

test('stale: a once-inject gap whose effect Go now performs', () => {
  const traces = { ...TRACES, 't-manual': { family: 'inject', effects: [{ ...TRACES['t-manual'].effects[0], go: TRACES['t-boot'].effects[0].go }] } };
  only(run({ doc: gapsDoc(FLOWS, GAPS, { traces }) }), 'stale entry: inject #t-manual run-now is now covered');
});

test('mismatch: an entry under the wrong node id fails', () => {
  const gaps = GAPS.map((g) => (g.id === 'http POST /api/m' ? { ...g, node: 'h-other' } : g));
  only(run({ doc: gapsDoc(FLOWS, gaps) }), 'http POST /api/m: listed for node h-other');
});

test('mismatch: an absent route may not be listed as test-only', () => {
  const gaps = GAPS.map((g) => (g.id === 'http POST /api/m' ? { ...g, category: 'test-only' } : g));
  only(run({ doc: gapsDoc(FLOWS, gaps) }), 'http POST /api/m: listed as test-only, but the check observes absent');
});

test('counts: a changed extraction fails against the pinned counts', () => {
  only(run({ doc: gapsDoc(FLOWS, GAPS, { pins: { node: { ...gapsDoc().pins.node, counts: { ...COUNTS, injectOnce: 6 } } } }) }), 'count injectOnce: extracted 1, pinned 6');
});

// ---- Resolver problems ---------------------------------------------------

test('resolver: an unreadable or misplaced registration is a problem, not a skip', () => {
  const go = edit(GO, ROUTES, '\tregister("GET", "/api/a", (*backend).a)\n', '\tregister("GET", "/api/a", (*backend).a)\n\tregister("GET", dynamicPath(), (*backend).d)\n');
  const late = [...go, { file: 'edge/go/cmd/osi-edge/late.go', text: 'package main\n\nfunc setup() {\n\tregister("GET", "/api/late", (*backend).late)\n}\n' }];
  const { problems } = inv.extractGo(late);
  assert.ok(problems.some((p) => p.includes('cannot resolve register("GET", dynamicPath()')), problems.join('\n'));
  assert.ok(problems.some((p) => p.includes('late.go:4: register(...) outside func init')), problems.join('\n'));
});

test('build constraints: stock, eventtrace and excluded files', () => {
  assert.strictEqual(inv.tierOf('package main\n', 'edge/go/a.go'), 'stock');
  assert.strictEqual(inv.tierOf('//go:build eventtrace\n\npackage main\n', 'edge/go/a.go'), 'test');
  assert.strictEqual(inv.tierOf('//go:build !eventtrace\n\npackage main\n', 'edge/go/a.go'), 'stock');
  assert.strictEqual(inv.tierOf('//go:build !arm64\n\npackage main\n', 'edge/go/a.go'), 'none');
  assert.strictEqual(inv.tierOf('//go:build ignore\n\npackage main\n', 'edge/go/a.go'), 'none');
  assert.strictEqual(inv.tierOf('package main\n', 'edge/go/x_arm64.go'), 'stock');
  assert.strictEqual(inv.tierOf('package main\n', 'edge/go/x_amd64.go'), 'none');
  assert.strictEqual(inv.tierOf('package main\n', 'edge/go/x_windows.go'), 'none');
  assert.strictEqual(inv.tierOf('//go:build linux && (arm64 || amd64)\n\npackage main\n', 'edge/go/a.go'), 'stock');
});

// ---- Release mode --------------------------------------------------------

test('release: every gap that is not a named hold fails, and every open finding; holds pass', () => {
  const r = run({ release: true });
  for (const g of GAPS.filter((x) => x.category !== 'hold')) only(r, `release: ${g.id} is`);
  only(r, 'release: open finding dead-code provision.deadKeys');
  assert.ok(!has(r.failures, 'release: http GET /api/journal/z'));
});

test('release: passes when only named holds remain', () => {
  const flows = FLOWS.filter((n) => !['h-gated', 'h-missing', 'h-opt', 't-test', 'q-out', 't-manual'].includes(n.id));
  const counts = { ...COUNTS, httpNodes: 6, httpPairs: 6, httpNonOptions: 6, httpLive: 4, httpLiveOptions: 0, httpLiveNonOptions: 4, injectNodes: 4, injectLive: 3, injectRecurring: 2, injectManual: 0, mqttOut: 1, mqttOutLive: 1 };
  const { 't-manual': _drop, ...traces } = TRACES;
  const doc = gapsDoc(flows, [gap('http GET /api/journal/z', 'h-held', 'hold', { hold: 'rul.0003' })], { traces, findings: [] });
  doc.pins.node.counts = counts;
  assert.deepStrictEqual(run({ flows, doc, release: true }).failures, []);
});

test('release and default: a hold must name an entry of holds', () => {
  const gaps = GAPS.map((g) => (g.hold ? { ...g, hold: 'rul.9999' } : g));
  only(run({ doc: gapsDoc(FLOWS, gaps), release: true }), 'category hold needs "hold" naming an entry of holds');
  only(run({ doc: gapsDoc(FLOWS, gaps) }), 'category hold needs "hold" naming an entry of holds');
});

// ---- List validation and pins --------------------------------------------

test('list: schema, version, duplicate ids and empty reasons are refused', () => {
  const doc = gapsDoc(FLOWS, GAPS.map((g) => ({ ...g })));
  doc.schema = 'other/1';
  doc.version = 0;
  doc.gaps.push({ ...doc.gaps[0] });
  doc.gaps[1].reason = '';
  const f = inv.checkGapsDoc(doc);
  for (const t of ['schema is "other/1"', 'version must be a positive integer', 'duplicate id', 'no specific reason']) assert.ok(has(f, t), t);
});

test('pins: the packet must be the pinned reference, with no fallback', () => {
  const doc = gapsDoc();
  const buf = Buffer.from(JSON.stringify(FLOWS));
  assert.deepStrictEqual(inv.checkPins(doc, { flowsBuf: buf, nodeRef: REF, referencePin: `${REF}\n` }), []);
  assert.ok(has(inv.checkPins(doc, { flowsBuf: buf, nodeRef: REF, referencePin: 'f'.repeat(40) }), 'edge/reference.pin is'));
  assert.ok(has(inv.checkPins(doc, { flowsBuf: buf, nodeRef: 'f'.repeat(40) }), 'is not the pinned reference'));
  assert.ok(has(inv.checkPins(doc, { flowsBuf: buf, nodeRef: REF.slice(0, 9) }), 'is not a full 40-hex commit id'));
  const other = Buffer.from(JSON.stringify(FLOWS.slice(1)));
  const f = inv.checkPins(doc, { flowsBuf: other, nodeRef: REF });
  assert.ok(has(f, 'sha256') && has(f, 'git blob'), f.join('\n'));
  assert.ok(has(inv.checkPins(doc, { flowsBuf: null, nodeRef: REF }), 'no flows.json in the packet'));
});

test('cli: exactly one Go source', () => {
  assert.throws(() => cli.parseArgs(['--flows', 'f.json']), /exactly one/);
  assert.throws(() => cli.parseArgs(['--go-ref', 'HEAD', '--go-root', '.']), /exactly one/);
  assert.throws(() => cli.parseArgs(['--go-root', '.', '--bogus']), /unknown argument/);
  assert.deepStrictEqual(cli.parseArgs(['--flows', 'f.json', '--node-ref', REF, '--go-ref', 'HEAD', '--release']), { release: true, json: false, flows: 'f.json', nodeRef: REF, goRef: 'HEAD' });
});

// Pinned (hash and edge/reference.pin) but unreadable input: the CLI returns
// 2, never an uncaught exception. The control run on the fixture returns 0.
test('cli: malformed flows, a non-array flows and input evaluate cannot read exit 2', () => {
  const pin = fs.readFileSync(path.join(ROOT, 'edge/reference.pin'), 'utf8').trim();
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'node-inventory-'));
  try {
    for (const g of GO) {
      fs.mkdirSync(path.dirname(path.join(dir, g.file)), { recursive: true });
      fs.writeFileSync(path.join(dir, g.file), g.text);
    }
    fs.writeFileSync(path.join(dir, 'timers.json'), JSON.stringify(TIMERS));
    const main = (flowsText, over = {}) => {
      const buf = Buffer.from(flowsText);
      const doc = gapsDoc(FLOWS, GAPS, over);
      doc.pins.node = { ...doc.pins.node, commit: pin, sha256: inv.sha256(buf), blob: inv.gitBlobId(buf) };
      fs.writeFileSync(path.join(dir, 'flows.json'), buf);
      fs.writeFileSync(path.join(dir, 'gaps.json'), JSON.stringify(doc));
      return cli.main(['--flows', path.join(dir, 'flows.json'), '--gaps', path.join(dir, 'gaps.json'), '--timers', path.join(dir, 'timers.json'), '--go-root', dir, '--json']);
    };
    assert.strictEqual(main(JSON.stringify(FLOWS)), 0);
    assert.strictEqual(main('[{"id": '), 2);
    assert.strictEqual(main('{}'), 2);
    assert.strictEqual(main(JSON.stringify(FLOWS), { removed: { ...REMOVED, pairs: [null] } }), 2);
  } finally {
    fs.rmSync(dir, { recursive: true, force: true });
  }
});

test('deferred cloud commands block release until the last row closes', () => {
  const row = { commandType: 'FORCE_EDGE_SYNC', source: 'de8abaa0:command-routing.js:270', owner: 'force sync', interim: 'pending' };
  const rows = [row, { ...row, commandType: 'SET_KIWI_INTERVAL', owner: 'item 8' }];
  assert.deepStrictEqual(cli.deferredFailures(rows, false), []);
  assert.deepStrictEqual(cli.deferredFailures(rows, true), [
    'release: deferred command FORCE_EDGE_SYNC (force sync)',
    'release: deferred command SET_KIWI_INTERVAL (item 8)',
  ]);
  assert.deepStrictEqual(cli.deferredFailures([], true), []);
  for (const bad of [undefined, {}, [null], [row, row], [{ ...row, source: 'no line' }], [{ ...row, owner: '' }], [{ ...row, interim: ' ' }]]) {
    assert.throws(() => cli.deferredFailures(bad, false), /dispatch inventory|duplicate deferred/);
  }
});

// ---- The committed list --------------------------------------------------

// Items without a name to match: covered only through anchors that hold.
const COUNTERPARTS = {
  'http OPTIONS /api/*': { node: 'h-opt', effect: 'fixture: the automatic OPTIONS answer', go: [A(`${ROUTES}:52`, 'openStore("foreign_keys=ON")')] },
  'mqtt-out #q-out': { node: 'q-out', effect: 'fixture: publishes Kiwi messages', go: [A(`${INGEST}:11`, 's.Handle("kiwi", kiwi)')] },
};
const withCounterparts = (counterparts, over = {}) => gapsDoc(FLOWS, GAPS.filter((g) => !COUNTERPARTS[g.id]), { counterparts, ...over });

test('counterpart: anchors cover an OPTIONS http-in and a dynamic publisher, and only those', () => {
  const r = run({ doc: withCounterparts(COUNTERPARTS) });
  assert.deepStrictEqual(r.failures, []);
  const status = (id) => r.observed.find((o) => o.id === id).status;
  assert.strictEqual(status('http OPTIONS /api/*'), 'covered');
  assert.strictEqual(status('mqtt-out #q-out'), 'covered');
  for (const [id, node] of [['http POST /api/m', 'h-missing'], ['http GET /api/journal/z', 'h-held'], ['timer t-test', 't-test'], ['mqtt-out devices/+/heartbeat', 'q-out2'], ['inject #t-manual run-now', 't-manual']]) {
    const x = run({ doc: withCounterparts({ ...COUNTERPARTS, [id]: { ...COUNTERPARTS['mqtt-out #q-out'], node } }) });
    assert.ok(x.failures.some((f) => f.startsWith(`counterpart ${id}: `)), `${id}\n${x.failures.join('\n')}`);
    assert.deepStrictEqual(x.observed.map((o) => o.status), r.observed.map((o) => o.status));
  }
});

test('counterpart: an anchor that is gone, commented out or test-only is a new gap', () => {
  const doc = withCounterparts(COUNTERPARTS);
  only(run({ doc, go: edit(GO, INGEST, 's.Handle("kiwi", kiwi)', '') }), 'mqtt-out #q-out');
  only(run({ doc, go: edit(GO, INGEST, 's.Handle("kiwi", kiwi)', '// s.Handle("kiwi", kiwi)') }), 'mqtt-out #q-out');
  only(run({ doc, go: edit(GO, INGEST, 'package ingest', '//go:build eventtrace\n\npackage ingest') }), 'mqtt-out #q-out');
});

test('counterpart: no anchor, wrong node, no effect or an unknown item is refused', () => {
  const q = COUNTERPARTS['mqtt-out #q-out'];
  const bad = (c) => run({ doc: withCounterparts({ ...COUNTERPARTS, 'mqtt-out #q-out': c }) });
  only(bad({ ...q, go: [] }), 'needs at least one anchor');
  only(bad({ ...q, node: 'q-in' }), 'counterpart mqtt-out #q-out: node "q-in"');
  only(bad({ ...q, effect: 'short' }), 'no effect description');
  only(bad({ ...q, go: [{ at: 'routes.go', text: q.go[0].text }] }), 'needs at "edge/go/');
  only(run({ doc: withCounterparts({ ...COUNTERPARTS, 'mqtt-out #gone': q }) }), 'not a live item');
});

test('counterpart: a gap or a hold listed for the same item still fails', () => {
  only(run({ doc: gapsDoc(FLOWS, GAPS, { counterparts: COUNTERPARTS }) }), 'mqtt-out #q-out');
  const held = GAPS.map((g) => (g.id === 'mqtt-out #q-out' ? gap(g.id, 'q-out', 'hold', { hold: 'rul.0003' }) : g));
  only(run({ doc: gapsDoc(FLOWS, held, { counterparts: COUNTERPARTS }) }), 'mqtt-out #q-out');
});

const LIST = JSON.parse(fs.readFileSync(path.join(__dirname, '../node-inventory-gaps.json'), 'utf8'));

test('committed list: well formed, pinned to edge/reference.pin, every gap located', () => {
  assert.deepStrictEqual(inv.checkGapsDoc(LIST), []);
  assert.strictEqual(fs.readFileSync(path.join(ROOT, 'edge/reference.pin'), 'utf8').trim(), LIST.pins.node.commit);
  for (const g of LIST.gaps) assert.ok(g.node && g.source.includes(g.node), g.id);
  assert.strictEqual(LIST.removed.pairs.length, 9);
  const c = LIST.pins.node.counts;
  assert.deepStrictEqual([c.injectLive, c.injectRecurring, c.injectOnce, c.injectManual, c.mqttInLive, c.httpLive, c.httpLiveOptions, c.httpLiveNonOptions], [30, 23, 6, 1, 9, 156, 10, 146]);
  assert.strictEqual(Object.keys(LIST.traces).filter((k) => !k.startsWith('_')).length, c.injectOnce + c.injectManual + c.mqttInLive);
});

// The pinned flows (this tree's bcm2712 copy, checked by hash) against this
// tree's edge/go. Plain files only: it runs, and must pass, in a sealed
// archive without git metadata.
test('committed list: the pinned flows against this tree\'s Go pass in default and release mode', () => {
  const flows = path.join(ROOT, LIST.pins.node.path);
  assert.ok(fs.existsSync(flows), `${LIST.pins.node.path} is missing`);
  assert.ok(fs.existsSync(path.join(ROOT, 'edge/go')), 'edge/go is missing');
  assert.strictEqual(cli.main(['--flows', flows, '--go-root', ROOT]), 0);
  assert.strictEqual(cli.main(['--flows', flows, '--go-root', ROOT, '--release']), 0);
});
