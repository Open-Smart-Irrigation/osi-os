'use strict';
// The dispatch-inventory verifier: negative controls on an in-memory repo, and
// the committed inventory, which may fail only on checks marked open.
const test = require('node:test'), assert = require('node:assert');
const fs = require('node:fs'), path = require('node:path');
const { verify, markdown, applyFixes, repoIO, requirePass, INVENTORY, MARKDOWN } = require('../verify-dispatch-inventory');
const { scan, stripGoComments } = require('../lib/dispatch-scan');

const ROOT = path.resolve(__dirname, '../../..');

// ---- In-memory repository ------------------------------------------------

const GO_ROUTES = `package main

func init() {
	register("POST", "/api/valve/:deveui", (*backend).commandValve)
	registerTimer("valve-once-tick", time.Minute, 0, (*backend).onceTick)
	registerUplink("strega", (*backend).ingestSTREGA)
	// register("POST", "/api/ghost", (*backend).ghost)
}

func (b *backend) commandValve(w http.ResponseWriter, r *http.Request) {
	if !validEUI(r) {
		return
	}
	b.dispatch(r.Context(), "A840410000000001")
}

func (b *backend) onceTick(ctx context.Context) error {
	b.dispatch(ctx, "A840410000000002")
	return nil
}

func (b *backend) ingestSTREGA(ctx context.Context, u ingest.Uplink) error {
	_, err := b.db.ExecContext(ctx, \`UPDATE devices SET current_state=? WHERE deveui=?\`, "OPEN", u.EUI)
	return err
}

func (b *backend) ghost() {
	b.radio.Delete(ctx, &api.DeleteDeviceRequest{DevEui: "X"})
}

func (b *backend) dispatch(ctx context.Context, eui string) {
	b.radio.Enqueue(ctx, &api.EnqueueDeviceQueueItemRequest{})
}

func validEUI(r *http.Request) bool {
	return len(r.URL.Path) > 0
}
`;
const SCHEMA = `CREATE TRIGGER trg_sync_devices_outbox_au AFTER UPDATE ON devices FOR EACH ROW BEGIN
  INSERT INTO sync_outbox(event_uuid) VALUES ('x');
END;
`;
const JS = `function normalizeDevice(eui) {
  if (!/^[0-9A-F]{16}$/.test(eui)) throw new Error('invalid_device_eui');
}
function onceWorker() {
  return dispatchDue();
}
function stregaUplink() {
  return writeObservation();
}
`;
const SCENARIO = JSON.stringify({ name: 'probe', steps: [{ id: 'open', http: { method: 'POST', path: '/api/valve/A840410000000001' } }, { id: 'tick', timer: 'valve-once-tick' }, { id: 'up', uplink: {} }] });

function fakeRepo(overrides = {}) {
  const files = {
    'edge/go/cmd/osi-edge/routes.go': GO_ROUTES,
    'database/seed-blank.sql': SCHEMA,
    'conf/x/dispatch.js': JS,
    'edge/harness/scenarios/probe.json': SCENARIO,
    ...overrides,
  };
  return {
    files,
    read: (p) => { if (!(p in files)) throw new Error('ENOENT ' + p); return files[p]; },
    exists: (p) => p in files,
    goFiles: () => Object.keys(files).filter((f) => f.startsWith('edge/go/') && f.endsWith('.go') && !f.endsWith('_test.go')).sort(),
    list: (d) => {
      const names = Object.keys(files).filter((f) => f.startsWith(d + '/') && !f.slice(d.length + 1).includes('/')).map((f) => f.slice(d.length + 1));
      return names.length ? names.sort() : null;
    },
  };
}

const check = (over = {}) => ({
  id: 'hex', what: 'deveui is 16 hex', js: 'conf/x/dispatch.js:2', jsExcerpt: "if (!/^[0-9A-F]{16}$/.test(eui))",
  go: 'edge/go/cmd/osi-edge/routes.go:11', goExcerpt: 'if !validEUI(r) {', order: 1, probe: 'edge/harness/scenarios/probe.json#open', status: 'ok', ...over,
});
function fakeInventory() {
  return {
    entries: [
      { id: 'manual', entry: { kind: 'http', name: 'POST /api/valve/:deveui', go: 'edge/go/cmd/osi-edge/routes.go:10', goExcerpt: 'func (b *backend) commandValve(' }, effects: ['enqueue'], checks: [check()] },
      { id: 'once', entry: { kind: 'timer', name: 'valve-once-tick', go: 'edge/go/cmd/osi-edge/routes.go:17', goExcerpt: 'func (b *backend) onceTick(' }, effects: ['enqueue'],
        checks: [check({ id: 'due', js: 'conf/x/dispatch.js:5', jsExcerpt: 'return dispatchDue();', go: 'edge/go/cmd/osi-edge/routes.go:18', goExcerpt: 'b.dispatch(ctx, "A840410000000002")', probe: 'edge/harness/scenarios/probe.json#tick' })] },
      { id: 'strega', entry: { kind: 'uplink', name: 'strega', go: 'edge/go/cmd/osi-edge/routes.go:22', goExcerpt: 'func (b *backend) ingestSTREGA(' }, effects: ['outbox', 'valve-state'],
        checks: [check({ id: 'obs', js: 'conf/x/dispatch.js:8', jsExcerpt: 'return writeObservation();', go: 'edge/go/cmd/osi-edge/routes.go:23', goExcerpt: '_, err := b.db.ExecContext(ctx, `UPDATE devices', probe: 'edge/harness/scenarios/probe.json#up' })] },
    ],
  };
}
const run = (inv = fakeInventory(), repo = fakeRepo()) => verify({ inventory: inv, io: repo, canary: false });
const problems = (r) => r.failures.map((f) => `${f.where}: ${f.problem}`).join('\n');

test('a complete inventory on the fixture repo passes', () => {
  const r = run();
  assert.deepStrictEqual(r.failures, [], problems(r));
  assert.strictEqual(r.counts.ok, 3);
});

test('the scan finds the three entry points and ignores the commented registration', () => {
  const repo = fakeRepo();
  const s = scan(repo.goFiles().map((f) => ({ file: f, text: repo.read(f) })), SCHEMA, [], { canary: false });
  const names = s.entries.filter((e) => e.kind !== 'startup').map((e) => `${e.kind} ${e.name}`).sort();
  assert.deepStrictEqual(names, ['http POST /api/valve/:deveui', 'timer valve-once-tick', 'uplink strega']);
  const manual = s.entries.find((e) => e.kind === 'http');
  assert.deepStrictEqual(Object.keys(manual.effects), ['enqueue']);
  assert.deepStrictEqual(manual.effects.enqueue.chain, ['(backend).commandValve', '(backend).dispatch']);
  assert.ok(s.entries.find((e) => e.kind === 'uplink').effects.outbox, 'UPDATE devices fires the outbox trigger');
});

test('a check with go null fails', () => {
  const inv = fakeInventory();
  inv.entries[0].checks[0].go = null;
  assert.match(problems(run(inv)), /manual\/hex: go is null/);
});

test('a check with probe null, a missing probe file or a missing step fails', () => {
  for (const [probe, re] of [[null, /probe is null/], ['edge/harness/scenarios/none.json#open', /probe file .* does not exist/], ['edge/harness/scenarios/probe.json#nope', /probe step "nope"/]]) {
    const inv = fakeInventory();
    inv.entries[0].checks[0].probe = probe;
    assert.match(problems(run(inv)), re);
  }
});

test('a check with status open fails and is counted', () => {
  const inv = fakeInventory();
  Object.assign(inv.entries[0].checks[0], { status: 'open', finding: 'B1' });
  const r = run(inv);
  assert.match(problems(r), /status open \(B1\)/);
  assert.strictEqual(r.counts.open, 1);
});

test('a missing file, a line past the end and a missing excerpt fail', () => {
  for (const [js, re] of [['conf/x/gone.js:2', /does not exist/], ['conf/x/dispatch.js:99', /has only/]]) {
    const inv = fakeInventory();
    inv.entries[0].checks[0].js = js;
    assert.match(problems(run(inv)), re);
  }
  const inv = fakeInventory();
  inv.entries[0].checks[0].jsExcerpt = 'not in the file';
  assert.match(problems(run(inv)), /excerpt .* not found/);
});

test('an excerpt that is not unique fails', () => {
  const inv = fakeInventory();
  inv.entries[0].checks[0].goExcerpt = 'return';
  assert.match(problems(run(inv)), /occurs \d+ times/);
});

test('a moved anchor fails, and --fix-lines moves the reference to it', () => {
  const repo = fakeRepo({ 'conf/x/dispatch.js': '// a new first line\n' + JS });
  const inv = fakeInventory();
  const r = run(inv, repo);
  assert.match(problems(r), /excerpt is now at line 3 \(run --fix-lines\)/);
  applyFixes(r.fixes);
  assert.strictEqual(inv.entries[0].checks[0].js, 'conf/x/dispatch.js:3');
  assert.deepStrictEqual(run(inv, repo).failures, []);
});

test('a Go entry point of each kind without an entry fails', () => {
  for (const [i, re] of [[0, /http POST \/api\/valve\/:deveui: reaches enqueue .* via \(backend\)\.commandValve > \(backend\)\.dispatch/], [1, /timer valve-once-tick: reaches enqueue/], [2, /uplink strega: reaches outbox/]]) {
    const inv = fakeInventory();
    inv.entries.splice(i, 1);
    assert.match(problems(run(inv)), re);
  }
});

test('an entry that claims a sink effect the scan cannot reach fails', () => {
  const inv = fakeInventory();
  inv.entries[1].effects.push('cloud-mqtt');
  assert.match(problems(run(inv)), /lists effect cloud-mqtt, but the scan finds no path/);
});

test('an entry for a route the Go code no longer registers fails', () => {
  const inv = fakeInventory();
  inv.entries[0].entry.name = 'POST /api/valve/:deveui/old';
  assert.match(problems(run(inv)), /no Go http entry point "POST \/api\/valve\/:deveui\/old"/);
});

test('an unclassified ChirpStack write fails the scan; reads do not', () => {
  const extra = '\nfunc (b *backend) other(ctx context.Context) {\n\tb.radio.Activate(ctx, &api.ActivateDeviceRequest{})\n\tb.radio.Get(ctx, &api.GetDeviceRequest{})\n}\n';
  const r = run(fakeInventory(), fakeRepo({ 'edge/go/cmd/osi-edge/routes.go': GO_ROUTES + extra }));
  assert.match(problems(r), /unclassified ChirpStack request api\.ActivateDeviceRequest/);
  assert.doesNotMatch(problems(r), /GetDeviceRequest/);
});

test('the canary fails when a sink class matches no Go site', () => {
  const repo = fakeRepo();
  const r = verify({ inventory: fakeInventory(), io: repo, canary: true });
  assert.match(problems(r), /canary: sink class cloud-mqtt matched no Go site/);
});

test('a registration whose name the scan cannot evaluate fails the scan', () => {
  const src = GO_ROUTES.replace('registerUplink("strega", (*backend).ingestSTREGA)', 'registerUplink(uplinkName(), (*backend).ingestSTREGA)');
  const r = run(fakeInventory(), fakeRepo({ 'edge/go/cmd/osi-edge/routes.go': src }));
  assert.match(problems(r), /registration call registerUplink\(\.\.\.\) names uplinkName\(\), which the scan cannot evaluate/);
});

test('a registration split over lines still parses', () => {
  const src = GO_ROUTES.replace('registerUplink("strega", (*backend).ingestSTREGA)', 'registerUplink(\n\t\t"strega", (*backend).ingestSTREGA)');
  const s = scan([{ file: 'edge/go/cmd/osi-edge/routes.go', text: src }], SCHEMA, [], { canary: false });
  assert.deepStrictEqual(s.problems, []);
  assert.ok(s.entries.find((e) => e.kind === 'uplink' && e.name === 'strega').effects.outbox);
});

test('a sink outside any function body fails the scan', () => {
  const extra = '\nvar startupPublish = b.cloud.Publish("devices/x/status", nil)\n';
  const r = run(fakeInventory(), fakeRepo({ 'edge/go/cmd/osi-edge/routes.go': GO_ROUTES + extra }));
  assert.match(problems(r), /sink site\(s\) in the file but .* inside function bodies/);
});

test('an awaited cloud publish is a cloud-mqtt sink', () => {
  const src = 'package main\n\nfunc (b *backend) h() {\n\tb.cloud.PublishAwait(ctx, "devices/x/command_ack", nil)\n}\n\nfunc init() {\n\tregister("POST", "/x", (*backend).h)\n}\n';
  const s = scan([{ file: 'edge/go/cmd/osi-edge/a.go', text: src }], '', [], { canary: false });
  assert.deepStrictEqual(Object.keys(s.entries.find((e) => e.kind === 'http').effects), ['cloud-mqtt']);
});

test('ServeHTTP is an entry point, so a direct dispatch from it needs an entry', () => {
  const extra = '\nfunc (b *backend) ServeHTTP(w http.ResponseWriter, r *http.Request) {\n\tif r.URL.Path == "/__test/open" {\n\t\tb.dispatch(r.Context(), "A840410000000003")\n\t}\n}\n';
  const r = run(fakeInventory(), fakeRepo({ 'edge/go/cmd/osi-edge/routes.go': GO_ROUTES + extra }));
  assert.match(problems(r), /http ServeHTTP: reaches enqueue/);
});

test('a local variable named like a package function is not a call edge', () => {
  const src = 'package main\n\nfunc run() {\n\tos.WriteFile("x", nil, 0)\n}\n\nfunc (b *backend) h(run string) {\n\tuse(run)\n}\n\nfunc init() {\n\tregister("GET", "/x", (*backend).h)\n}\n';
  const s = scan([{ file: 'edge/go/cmd/osi-edge/a.go', text: src }], '', [], { canary: false });
  assert.deepStrictEqual(s.entries.find((e) => e.kind === 'http').effects, {});
});

// ---- Typed call resolution (regressions from the 18 Dec drift batch) ------

const A = 'edge/go/cmd/osi-edge/a.go';
const scanGo = (text, extra = [], schema = '') => scan([{ file: A, text }, ...extra], schema, [], { canary: false });
const effectsOf = (s, key) => {
  const e = s.entries.find((x) => `${x.kind} ${x.name}` === key);
  assert.ok(e, `no entry ${key}; have ${s.entries.map((x) => x.kind + ' ' + x.name).join(', ')}`);
  return e.effects;
};
const REG = (h) => `\nfunc init() {\n\tregister("GET", "/x", (*backend).${h})\n}\n`;
const RELEASE = 'package main\n\ntype radioIngest struct{}\n\nfunc (r *radioIngest) release() {\n\tos.WriteFile("x", nil, 0)\n}\n\ntype farmRows struct {\n\trelease func()\n\tuser    string\n}\n\nfunc (f *farmRows) Close() {\n\tf.release()\n}\n';

test('a call through a func-typed struct field is not an edge to a method of that name', () => {
  // The false (farmRows).Close > (radioIngest).release edge.
  const s = scanGo(RELEASE + '\nfunc (b *backend) h() {\n\tvar rows farmRows\n\trows.Close()\n}\n' + REG('h'));
  assert.deepStrictEqual(effectsOf(s, 'http GET /x'), {});
  assert.deepStrictEqual(s.ambiguous, []);
});

test('a field read is not a call edge', () => {
  const src = RELEASE + '\ntype localDelivery struct{}\n\nfunc (l *localDelivery) user() {\n\tos.Remove("y")\n}\n\nfunc (b *backend) h(c farmRows) {\n\tuse(c.user)\n}\n' + REG('h');
  assert.deepStrictEqual(effectsOf(scanGo(src), 'http GET /x'), {});
});

test('a typed method call keeps its edge', () => {
  const s = scanGo(RELEASE + '\nfunc (b *backend) h() {\n\tr := &radioIngest{}\n\tr.release()\n}\n' + REG('h'));
  const site = effectsOf(s, 'http GET /x')['file-write'];
  assert.ok(site, 'file-write reached');
  assert.deepStrictEqual(site.nameOnly, []);
  assert.match(site.chain.join(' > '), /\(radioIngest\)\.release/);
});

test('a chained selector resolves through the field type', () => {
  const src = 'package main\n\ntype farmDB struct{}\n\nfunc (d *farmDB) wipe() {\n\tos.Remove("x")\n}\n\ntype backend struct {\n\tdb *farmDB\n}\n\nfunc (b *backend) h() {\n\tb.db.wipe()\n}\n' + REG('h');
  const site = effectsOf(scanGo(src), 'http GET /x')['file-write'];
  assert.ok(site, 'file-write reached through b.db.wipe()');
  assert.deepStrictEqual(site.nameOnly, []);
});

test('an unexported method of another package is never a candidate', () => {
  const other = { file: 'edge/go/internal/store/store.go', text: 'package store\n\ntype T struct{}\n\nfunc (t *T) flush() {\n\tos.WriteFile("x", nil, 0)\n}\n' };
  const s = scanGo('package main\n\nfunc (b *backend) h(v unknown) {\n\tv.flush()\n}\n' + REG('h'), [other]);
  assert.deepStrictEqual(effectsOf(s, 'http GET /x'), {});
});

test('an interface call is a name-only edge and is reported as ambiguous', () => {
  const src = 'package main\n\ntype store interface {\n\tsave() error\n}\n\ntype fileStore struct{}\n\nfunc (fileStore) save() error {\n\treturn os.WriteFile("x", nil, 0)\n}\n\nfunc (b *backend) h(s store) {\n\ts.save()\n}\n' + REG('h');
  const s = scanGo(src);
  const site = effectsOf(s, 'http GET /x')['file-write'];
  assert.ok(site, 'the name-only edge is kept');
  assert.ok(site.nameOnly.length > 0);
  assert.ok(s.ambiguous.some((a) => a.name === 'save' && a.candidates.includes('(fileStore).save')), JSON.stringify(s.ambiguous));
});

test('closure, constant-named and range-loop registrations are entry points', () => {
  const src = 'package main\n\nconst pathX = "/api/x"\n\nfunc init() {\n\tregister(\n\t\t"POST", pathX,\n\t\tfunc(b *backend, w http.ResponseWriter, r *http.Request) {\n\t\t\tos.WriteFile("x", nil, 0)\n\t\t})\n\tfor _, n := range []string{"a", "b"} {\n\t\tregisterTimer("t-"+n, time.Minute, 0, (*backend).tick)\n\t}\n}\n\nfunc (b *backend) tick(ctx context.Context) error {\n\treturn nil\n}\n';
  const s = scanGo(src);
  assert.ok(effectsOf(s, 'http POST /api/x')['file-write']);
  assert.deepStrictEqual(effectsOf(s, 'timer t-a'), {});
  assert.deepStrictEqual(effectsOf(s, 'timer t-b'), {});
  assert.deepStrictEqual(s.problems, []);
});

test('SQL in a package constant is charged to the function that runs it', () => {
  const src = 'package main\n\nconst wipeSQL = `UPDATE devices SET x=1`\n\nfunc (b *backend) h() {\n\tb.db.Exec(wipeSQL)\n}\n' + REG('h');
  assert.ok(effectsOf(scanGo(src, [], SCHEMA), 'http GET /x').outbox);
});

test('a package initializer call is charged to startup, not to its readers', () => {
  const src = 'package main\n\nvar traceFile = openTrace()\n\nfunc openTrace() string {\n\tos.WriteFile("trace", nil, 0)\n\treturn "trace"\n}\n\nfunc main() {\n}\n\nfunc (b *backend) h() {\n\tuse(traceFile)\n}\n' + REG('h');
  const s = scanGo(src);
  assert.ok(effectsOf(s, 'startup main')['file-write']);
  assert.deepStrictEqual(effectsOf(s, 'http GET /x'), {});
});

test('ChirpStack provisioning requests are the provision effect', () => {
  const src = 'package main\n\nfunc (b *backend) h() {\n\tb.cs.Create(ctx, &api.CreateTenantRequest{})\n}\n' + REG('h');
  assert.deepStrictEqual(Object.keys(effectsOf(scanGo(src), 'http GET /x')), ['provision']);
});

test('a test-only gated route table is not walked; a stock one is split into routes', () => {
  const src = 'package main\n\ntype route struct {\n\tmethod   string\n\tsegments []string\n\thandler  handlerFunc\n}\n\nvar gatedRoutes = []route{\n\t{method: "POST", segments: split("/api/g"), handler: (*backend).g},\n}\n\nfunc (b *backend) ServeHTTP(w http.ResponseWriter, r *http.Request) {\n\trt, p, allow, malformed := lookup(r.Method, requestTargetPath(r))\n\tif rt == nil && allow == "" && b.gate != nil {\n\t\trt, p, allow, malformed = lookupIn(gatedRoutes, r.Method, requestTargetPath(r))\n\t}\n\t_, _ = p, malformed\n}\n\nfunc (b *backend) g(w http.ResponseWriter, r *http.Request) {\n\tos.WriteFile("g", nil, 0)\n}\n';
  const off = scanGo(src);
  assert.deepStrictEqual(effectsOf(off, 'http ServeHTTP'), {});
  assert.ok(!off.entries.some((e) => e.name === 'POST /api/g'));
  assert.deepStrictEqual(off.gated.map((t) => [t.table, t.tier]), [['gatedRoutes', 'test']]);
  const on = scanGo(src + '\nfunc wire(b *backend) {\n\tb.gate = &gate{}\n}\n');
  assert.ok(effectsOf(on, 'http POST /api/g')['file-write']);
  assert.deepStrictEqual(effectsOf(on, 'http ServeHTTP'), {});
});

test('a file behind a build tag the stock binary does not set is not scanned', () => {
  const tagged = { file: 'edge/go/cmd/osi-edge/trace.go', text: '//go:build eventtrace\n\npackage main\n\nfunc (b *backend) h() {\n\tos.WriteFile("t", nil, 0)\n}\n\nfunc init() {\n\tregister("GET", "/t", (*backend).h)\n}\n' };
  const s = scanGo('package main\n', [tagged]);
  assert.deepStrictEqual(s.unshipped, ['edge/go/cmd/osi-edge/trace.go']);
  assert.ok(!s.entries.some((e) => e.name === 'GET /t'));
});

const REBOOT_GO = 'package main\n\nfunc (b *backend) scheduleReboot() {\n\ttime.AfterFunc(rebootDelay, b.systemReboot)\n}\n\nfunc (b *backend) h() {\n\tb.scheduleReboot()\n}\n\nfunc init() {\n\tregister("POST", "/r", (*backend).h)\n}\n';
const rebootFile = (text, file = 'edge/go/cmd/osi-edge/reboot.go') => ({ file, text });

test('the reboot executor armed in scheduleReboot is the reboot effect of its callers', () => {
  const s = scan([rebootFile(REBOOT_GO)], '', [], { canary: false });
  assert.deepStrictEqual(s.problems, []);
  assert.ok(effectsOf(s, 'http POST /r').reboot);
  assert.deepStrictEqual(s.sinkSites.filter((x) => x.effect === 'reboot').map((x) => [x.file, x.func, x.line]), [['edge/go/cmd/osi-edge/reboot.go', 'scheduleReboot', 4]]);
});

test('a second reboot arming site, or one outside scheduleReboot in reboot.go, fails the scan', () => {
  const twice = REBOOT_GO.replace('\tb.scheduleReboot()\n', '\tb.scheduleReboot()\n\ttime.AfterFunc(rebootDelay, b.systemReboot)\n');
  assert.match(scan([rebootFile(twice)], '', [], { canary: false }).problems.join('\n'), /reboot: 2 arming site\(s\).*only scheduleReboot in edge\/go\/cmd\/osi-edge\/reboot\.go may arm/);
  assert.match(scan([rebootFile(REBOOT_GO, 'edge/go/cmd/osi-edge/other.go')], '', [], { canary: false }).problems.join('\n'), /reboot: 1 arming site\(s\) \(edge\/go\/cmd\/osi-edge\/other\.go:4 scheduleReboot\)/);
  const renamed = REBOOT_GO.split('scheduleReboot').join('armReboot');
  assert.match(scan([rebootFile(renamed)], '', [], { canary: false }).problems.join('\n'), /reboot: 1 arming site\(s\) \(edge\/go\/cmd\/osi-edge\/reboot\.go:4 armReboot\)/);
});

test('the canary fails when nothing arms the reboot executor', () => {
  const r = verify({ inventory: fakeInventory(), io: fakeRepo(), canary: true });
  assert.match(problems(r), /canary: sink class reboot matched no Go site/);
});

test('comment stripping keeps line numbers and string contents', () => {
  const src = 'a // b\n/* c\nd */ e "//f" `/*g*/`\n';
  const out = stripGoComments(src);
  assert.strictEqual(out.split('\n').length, src.split('\n').length);
  assert.match(out, /"\/\/f" `\/\*g\*\/`/);
  assert.doesNotMatch(out, /\bb\b|\bc\b|\bd\b/);
});

// ---- Go and shell probes (part 2) -------------------------------------------

const GO_TEST = 'package main\n\nimport "testing"\n\nfunc TestLinkedOutbox(t *testing.T) {\n\tt.Run("one row per frame", func(t *testing.T) {})\n}\n\nfunc TestLinkedOutboxTwice(t *testing.T) {\n\tt.Run("a", func(t *testing.T) {})\n\tt.Run("a", func(t *testing.T) {})\n}\n';
const probeRepo = (extra = {}) => fakeRepo({
  'edge/go/go.mod': 'module osi-edge\n\ngo 1.27\n',
  'edge/go/cmd/osi-edge/linked_test.go': GO_TEST,
  'edge/go/cmd/osi-edge/c3_test.go': '//go:build linux && c3integration\n\npackage main\n\nfunc TestHostOnly(t *testing.T) {\n}\n',
  'edge/go/cmd/osi-edge/linux_test.go': '//go:build linux\n\npackage main\n\nfunc TestLinuxOnly(t *testing.T) {\n}\n',
  'edge/package/test/init.test.sh': "#!/bin/sh\necho 'init tests: PASS'\n",
  ...extra,
});
const withProbe = (over) => { const inv = fakeInventory(); Object.assign(inv.entries[0].checks[0], over); return inv; };
const probeFailures = (inv, repo = probeRepo()) => run(inv, repo).failures.map((f) => f.problem);

test('a go: probe resolves to one stock test function, and a subtest to one t.Run literal', () => {
  for (const probe of ['go:edge/go/cmd/osi-edge#TestLinkedOutbox', 'go:edge/go/cmd/osi-edge#TestLinkedOutbox/one_row_per_frame', 'go:edge/go/cmd/osi-edge#TestLinuxOnly']) {
    const r = run(withProbe({ probe }), probeRepo());
    assert.deepStrictEqual(r.failures, [], probe + '\n' + problems(r));
    assert.strictEqual(r.counts.probes.go, 1);
  }
});

test('a go: probe fails on a missing package, test or subtest, a duplicate, or a test outside the stock run', () => {
  const cases = [
    ['go:edge/go/cmd/nope#TestLinkedOutbox', /probe package edge\/go\/cmd\/nope does not exist/],
    ['go:edge/go/cmd/osi-edge#TestLinked', /Go test TestLinked not found/],
    ['go:edge/go/cmd/osi-edge#TestLinkedOutbox/one_row', /subtest "one_row" is not a t\.Run literal/],
    ['go:edge/go/cmd/osi-edge#TestLinkedOutboxTwice/a', /subtest "a" occurs 2 times/],
    ['go:edge/go/cmd/osi-edge#TestHostOnly', /behind build constraint "linux && c3integration", outside the stock test run/],
  ];
  for (const [probe, re] of cases) assert.match(probeFailures(withProbe({ probe })).join('\n'), re, probe);
  const dup = probeRepo({ 'edge/go/cmd/osi-edge/again_test.go': 'package main\n\nfunc TestLinkedOutbox(t *testing.T) {\n}\n' });
  assert.match(probeFailures(withProbe({ probe: 'go:edge/go/cmd/osi-edge#TestLinkedOutbox' }), dup).join('\n'), /defined 2 times/);
});

test('an sh: probe needs its script and the exact line in it; an unknown probe form fails', () => {
  assert.deepStrictEqual(probeFailures(withProbe({ probe: 'sh:edge/package/test/init.test.sh#init tests: PASS' })), []);
  assert.match(probeFailures(withProbe({ probe: 'sh:edge/package/test/init.test.sh#init tests: FAIL' })).join('\n'), /probe line "init tests: FAIL" is not in/);
  assert.match(probeFailures(withProbe({ probe: 'sh:edge/package/test/gone.sh#x' })).join('\n'), /probe script edge\/package\/test\/gone\.sh does not exist/);
  assert.match(probeFailures(withProbe({ probe: 'TestLinkedOutbox' })).join('\n'), /is not edge\/harness\/scenarios/);
});

test('a probes list needs every probe; empty, duplicated or combined with probe fails', () => {
  const ok = 'go:edge/go/cmd/osi-edge#TestLinkedOutbox';
  const inv = withProbe({ probe: undefined, probes: [ok, 'edge/harness/scenarios/probe.json#open'] });
  delete inv.entries[0].checks[0].probe;
  const r = run(inv, probeRepo());
  assert.deepStrictEqual(r.failures, [], problems(r));
  assert.deepStrictEqual(r.counts.probes, { scenario: 3, go: 1, sh: 0 });
  const one = (over) => { const i = withProbe(over); if (!('probe' in over)) delete i.entries[0].checks[0].probe; return probeFailures(i).join('\n'); };
  assert.match(one({ probes: [ok, 'go:edge/go/cmd/osi-edge#TestGone'] }), /probes: Go test TestGone not found/);
  assert.match(one({ probes: [] }), /probes is not a nonempty list/);
  assert.match(one({ probes: [ok, ok] }), /probes lists the same probe twice/);
  assert.match(one({ probe: ok, probes: [ok] }), /check has both probe and probes/);
});

test("a check's effect must be one of its entry's effects", () => {
  assert.deepStrictEqual(probeFailures(withProbe({ effect: 'enqueue' })), []);
  assert.match(probeFailures(withProbe({ effect: 'outbox' })).join('\n'), /effect "outbox" is not one of the entry's effects/);
});

// ---- --require-pass on go test -v logs --------------------------------------

const passInventory = (probes) => ({ entries: [{ id: 'e', checks: [{ id: 'c', probes }] }] });
const passRepo = { exists: (p) => p === 'edge/go/go.mod', read: () => 'module osi-edge\n' };
const goLog = (pkg, lines, status = 'ok') => [...lines, status === 'ok' ? 'PASS' : 'FAIL', `${status}  \t${pkg}\t0.5s`].join('\n');
const PKG = 'osi-edge/cmd/osi-edge';
const rp = (probes, logs) => requirePass(passRepo, passInventory(probes), logs.map((text, i) => ({ name: `log${i}`, text })));
const why = (r) => r.results.map((x) => x.ok ? 'ok' : x.why);

test('--require-pass accepts an exact top-level PASS in a clean block of the probe package', () => {
  const log = goLog(PKG, ['=== RUN   TestLinkedOutbox', '=== RUN   TestLinkedOutbox/one_row_per_frame', '--- PASS: TestLinkedOutbox (0.01s)', '    --- PASS: TestLinkedOutbox/one_row_per_frame (0.00s)']);
  const r = rp(['go:edge/go/cmd/osi-edge#TestLinkedOutbox', 'go:edge/go/cmd/osi-edge#TestLinkedOutbox/one_row_per_frame', 'edge/harness/scenarios/x.json#s'], [log]);
  assert.deepStrictEqual(why(r), ['ok', 'ok']);
  assert.strictEqual(r.scenario, 1);
  assert.strictEqual(r.results[0].at, 'log0:3');
});

test('--require-pass refuses another package, a FAIL or panic in the package, a prefix name, a missing subtest and a repeated PASS', () => {
  const P = 'go:edge/go/cmd/osi-edge#TestLinkedOutbox';
  const pass = '--- PASS: TestLinkedOutbox (0.01s)';
  assert.match(why(rp([P], [goLog('osi-edge/internal/farmboot', [pass])]))[0], /no block for package osi-edge\/cmd\/osi-edge/);
  assert.match(why(rp([P], [goLog(PKG, [pass, '--- FAIL: TestOther (0.01s)'], 'FAIL')]))[0], /is not clean/);
  assert.match(why(rp([P], [goLog(PKG, [pass]), goLog(PKG, ['--- FAIL: TestOther (0.01s)'], 'FAIL')]))[0], /is not clean/);
  assert.match(why(rp([P], [goLog(PKG, [pass, 'panic: boom'])]))[0], /panic/);
  assert.match(why(rp([P], [goLog(PKG, ['--- PASS: TestLinkedOutboxTwice (0.01s)'])]))[0], /no "--- PASS: TestLinkedOutbox \(" in package/);
  assert.match(why(rp([P], [goLog(PKG, ['    --- PASS: TestLinkedOutbox (0.01s)'])]))[0], /no "--- PASS: TestLinkedOutbox \(" in package/);
  assert.match(why(rp([P + '/one_row'], [goLog(PKG, [pass])]))[0], /no " {4}--- PASS: TestLinkedOutbox\/one_row \("/);
  assert.match(why(rp([P], [goLog(PKG, [pass]), goLog(PKG, [pass])]))[0], /occurs 2 times/);
  assert.match(why(rp([P], ['--- PASS: TestLinkedOutbox (0.01s)']))[0], /no block for package/);
});

test('--require-pass needs the exact shell line in a log with no FAIL line', () => {
  const S = 'sh:edge/package/test/init.test.sh#init tests: PASS';
  assert.deepStrictEqual(why(rp([S], ['ok 1 - start\ninit tests: PASS'])), ['ok']);
  assert.match(why(rp([S], ['FAIL: hold refused\ninit tests: PASS']))[0], /log0:1 is a FAIL line/);
  assert.match(why(rp([S], ['init tests: PASSED']))[0], /no line "init tests: PASS" in any log/);
});

// ---- UCI configuration writes (part 2) ----------------------------------------

const MAIN = 'edge/go/cmd/osi-edge/acct.go';
const PROV = 'edge/go/internal/provision/bindings.go';
const uciScan = (main, prov, canary = false) => scan([
  { file: MAIN, text: 'package main\n\ntype fileAccountIO struct{ uci func(...string) (string, int, error) }\n\n' + main + REG('h') },
  { file: PROV, text: 'package provision\n\n' + prov },
], '', [], { canary });
const uciSinks = (s) => s.sinkSites.filter((x) => x.sink.startsWith('uci ')).map((x) => `${x.file.replace(/.*\//, '')}:${x.line} ${x.sink}`);

test('UCI set, delete, commit and batch are file-write sinks at their exec sites; get, show and revert are not', () => {
  const main = 'func (b *backend) h(f *fileAccountIO) {\n\tf.uci("-q", "get", "osi-server.cloud.a")\n\tf.uci("-q", "revert", "osi-server.cloud.a")\n\tf.uci("set", "osi-server.cloud.a=b")\n\tf.uci("-q", "delete", "osi-server.cloud.a")\n\tf.uci("commit", "osi-server")\n\tf.uci("show", "osi-server")\n}\n';
  const prov = 'func apply(ctx context.Context) {\n\trun(ctx, confDir, nil, "get", "osi-server.cloud.a")\n\trun(ctx, confDir, delta, batch, "batch")\n\trun(ctx, confDir, delta, nil, "commit", uciPackage)\n}\n';
  const s = uciScan(main, prov);
  assert.deepStrictEqual(uciSinks(s), ['acct.go:8 uci set', 'acct.go:9 uci delete', 'acct.go:10 uci commit', 'bindings.go:5 uci batch', 'bindings.go:6 uci commit']);
  const e = effectsOf(s, 'http GET /x')['file-write'];
  assert.ok(e && e.sink.startsWith('uci '), JSON.stringify(e));
});

test('a UCI write pattern of one package does not match in another, and a stale pattern trips the canary', () => {
  const s = uciScan('func (b *backend) h() {\n\trun(ctx, confDir, delta, nil, "commit", "x")\n}\n', 'func x(f *T) {\n\tf.uci("set", "a=b")\n}\n');
  assert.deepStrictEqual(uciSinks(s), []);
  const c = uciScan('func (b *backend) h() {}\n', 'func x() {}\n', true);
  assert.ok(c.problems.some((p) => /canary: UCI write pattern .* for package main matched no Go site/.test(p)), c.problems.join('\n'));
  assert.ok(c.problems.some((p) => /canary: UCI write pattern .* for package provision matched no Go site/.test(p)), c.problems.join('\n'));
});

// ---- Call resolution table (Kimi review, part 2) ------------------------------

const STORE = 'type store struct{}\n\nfunc (s *store) save() {\n\tos.WriteFile("x", nil, 0)\n}\n\nfunc openStore() *store { return &store{} }\n';
const INTERNAL = { file: 'edge/go/internal/store/store.go', text: 'package store\n\nfunc Flush() {\n\tos.WriteFile("x", nil, 0)\n}\n' };
const resolution = [
  // [name, handler body and declarations, extra files, module, expected: 'typed' | 'name-only' | 'none']
  ['embedded value', 'type base struct{}\n\nfunc (base) persist() {\n\tos.WriteFile("x", nil, 0)\n}\n\ntype wrapper struct {\n\tbase\n}\n\nfunc (b *backend) h() {\n\tvar w wrapper\n\tw.persist()\n}\n', [], null, 'typed'],
  ['embedded pointer', STORE + '\ntype wrap struct {\n\t*store\n}\n\nfunc (b *backend) h() {\n\tw := wrap{}\n\tw.save()\n}\n', [], null, 'typed'],
  ['method value passed', STORE + '\nfunc call(f func()) { f() }\n\nfunc (b *backend) h() {\n\ts := &store{}\n\tcall(s.save)\n}\n', [], null, 'typed'],
  ['method value stored', STORE + '\nfunc (b *backend) h() {\n\ts := &store{}\n\tf := s.save\n\tf()\n}\n', [], null, 'typed'],
  ['call result in a variable', STORE + '\nfunc (b *backend) h() {\n\ts := openStore()\n\ts.save()\n}\n', [], null, 'typed'],
  ['chained call result', STORE + '\nfunc (b *backend) h() {\n\topenStore().save()\n}\n', [], null, 'name-only'],
  ['unknown call result', STORE + '\nfunc (b *backend) h() {\n\tmystery().save()\n}\n', [], null, 'name-only'],
  ['generic function, explicit', 'func writeAll[T any](v T) {\n\tos.WriteFile("x", nil, 0)\n}\n\nfunc (b *backend) h() {\n\twriteAll[int](1)\n}\n', [], null, 'typed'],
  ['generic function, inferred', 'func writeAll[T any](v T) {\n\tos.WriteFile("x", nil, 0)\n}\n\nfunc (b *backend) h() {\n\twriteAll(1)\n}\n', [], null, 'typed'],
  ['generic type method', 'type box[T any] struct{ v T }\n\nfunc (x *box[T]) put() {\n\tos.WriteFile("x", nil, 0)\n}\n\nfunc (b *backend) h() {\n\tvar x box[int]\n\tx.put()\n}\n', [], null, 'typed'],
  ['internal package-qualified call', 'import (\n\t"osi-edge/internal/store"\n)\n\nfunc (b *backend) h() {\n\tstore.Flush()\n}\n', [INTERNAL], 'osi-edge', 'typed'],
  ['internal call, module unknown', 'import (\n\t"osi-edge/internal/store"\n)\n\nfunc (b *backend) h() {\n\tstore.Flush()\n}\n', [INTERNAL], null, 'typed'],
  ['outside package with an internal directory name', 'import (\n\t"example.com/store"\n)\n\nfunc (b *backend) h() {\n\tstore.Flush()\n}\n', [INTERNAL], null, 'none'],
  ['outside package, module known', 'import (\n\t"example.com/internal/store"\n)\n\nfunc (b *backend) h() {\n\tstore.Flush()\n}\n', [INTERNAL], 'osi-edge', 'none'],
  // A method of *T for a T of another package is that package's code: T is
  // concrete, since Go has no method call through a pointer to an interface.
  ['method of a pointer to an outside type, field', 'import (\n\t"example.com/mgr"\n)\n\n' + STORE + '\ntype client struct {\n\tm *mgr.Manager\n}\n\nfunc (b *backend) h() {\n\tvar c client\n\tc.m.save()\n}\n', [], 'osi-edge', 'none'],
  ['method of a pointer to an outside type, parameter', 'import (\n\t"example.com/mgr"\n)\n\n' + STORE + '\nfunc run(m *mgr.Manager) {\n\tm.save()\n}\n\nfunc (b *backend) h() {\n\trun(nil)\n}\n', [], 'osi-edge', 'none'],
  // Without the pointer the outside type may be an interface our type
  // implements: the name-only edge stays.
  ['method of an outside type that may be an interface', 'import (\n\t"example.com/mgr"\n)\n\n' + STORE + '\ntype client struct {\n\tm mgr.Manager\n}\n\nfunc (b *backend) h() {\n\tvar c client\n\tc.m.save()\n}\n', [], 'osi-edge', 'name-only'],
  ['method of a pointer to an own type keeps its edge', 'import (\n\t"osi-edge/internal/store"\n)\n\nfunc (b *backend) h(s *store.Box) {\n\ts.Flush()\n}\n', [{ file: 'edge/go/internal/store/store.go', text: 'package store\n\ntype Box struct{}\n\nfunc (x *Box) Flush() {\n\tos.WriteFile("x", nil, 0)\n}\n' }], 'osi-edge', 'typed'],
];
for (const [name, body, extra, module, want] of resolution) {
  test(`call resolution: ${name} is ${want}`, () => {
    const s = scan([{ file: A, text: 'package main\n\n' + body + REG('h') }, ...extra], '', [], { canary: false, module });
    const site = effectsOf(s, 'http GET /x')['file-write'];
    if (want === 'none') { assert.strictEqual(site, undefined, JSON.stringify(site)); return; }
    assert.ok(site, 'file-write reached');
    if (want === 'typed') assert.deepStrictEqual(site.nameOnly, [], JSON.stringify(site));
    else {
      assert.ok(site.nameOnly.length > 0, JSON.stringify(site));
      assert.ok(s.ambiguous.some((a) => a.name === 'save'), JSON.stringify(s.ambiguous));
    }
  });
}

// ---- The committed inventory ----------------------------------------------

test('the committed inventory fails only on checks marked open', () => {
  const io = repoIO(ROOT);
  const inventory = JSON.parse(io.read(INVENTORY));
  const r = verify({ inventory, io });
  const openIds = new Set();
  for (const e of inventory.entries) for (const c of e.checks) if (c.status === 'open') openIds.add(`${e.id}/${c.id}`);
  // Only the three blocking markers are waived on an open check; a broken
  // reference or probe on an open check still fails.
  const waived = /^(status open|go is null|probe is null)/;
  const other = r.failures.filter((f) => !(openIds.has(f.where) && waived.test(f.problem)));
  assert.deepStrictEqual(other, [], problems({ failures: other }));
  assert.ok(r.counts.checks >= 100, 'inventory keeps its checks');
});

test('the committed DISPATCH-INVENTORY.md matches --markdown', () => {
  const io = repoIO(ROOT);
  const inventory = JSON.parse(io.read(INVENTORY));
  const expected = markdown(inventory, verify({ inventory, io })) + '\n';
  assert.strictEqual(fs.readFileSync(path.join(ROOT, MARKDOWN), 'utf8'), expected, 'regenerate with: node edge/harness/verify-dispatch-inventory.js --write-markdown');
});
