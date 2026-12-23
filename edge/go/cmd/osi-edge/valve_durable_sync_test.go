package main

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"

	"osi-edge/internal/jsvalue"
)

// syncProbe records the statements that decide whether a claim is on disk, in
// the order the real driver runs them, and injects faults below the backend.
// Production code has no hook for it.
type syncProbe struct {
	mu     sync.Mutex
	events []string
	opened int
	// refuse fails PRAGMA synchronous=FULL, ignore drops it as modernc does
	// with a cancelled context, breakCommit fails a COMMIT under FULL,
	// keepFull fails the return to NORMAL.
	refuse, ignore, breakCommit, keepFull bool
	// onFull and onCommit run right after that step succeeded.
	onFull, onCommit func()
}

func (p *syncProbe) note(format string, args ...any) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.events = append(p.events, fmt.Sprintf(format, args...))
}

func (p *syncProbe) take() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	events := p.events
	p.events = nil
	return events
}

type syncProbeConnector struct {
	base  driver.Driver
	dsn   string
	probe *syncProbe
}

func (c syncProbeConnector) Driver() driver.Driver { return c.base }
func (c syncProbeConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.base.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	c.probe.opened++
	return &syncProbeConn{textConn: conn.(*textConn), probe: c.probe}, nil
}

type syncProbeConn struct {
	*textConn
	probe *syncProbe
	inTx  bool
}

// level reads the setting SQLite will apply, below the backend's own readback.
func (c *syncProbeConn) level() int64 {
	rows, err := c.textConn.QueryContext(context.Background(), "PRAGMA synchronous", nil)
	if err != nil {
		return -1
	}
	defer rows.Close()
	row := make([]driver.Value, 1)
	if rows.Next(row) != nil {
		return -1
	}
	return row[0].(int64)
}

func (c *syncProbeConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	full := query == "PRAGMA synchronous=FULL"
	if full && c.probe.refuse {
		return nil, errors.New("injected sync refusal")
	}
	if full && c.probe.ignore {
		return driver.ResultNoRows, nil
	}
	if query == "PRAGMA synchronous=NORMAL" && c.probe.keepFull {
		return nil, errors.New("injected restore failure")
	}
	result, err := c.textConn.ExecContext(ctx, query, args)
	switch {
	case strings.HasPrefix(query, "PRAGMA synchronous="):
		c.probe.note("set %d", c.level())
	case !c.inTx:
		c.probe.note("autocommit")
	}
	if full && c.probe.onFull != nil {
		c.probe.onFull()
	}
	return result, err
}

func (c *syncProbeConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	tx, err := c.textConn.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	c.inTx = true
	c.probe.note("begin")
	return syncProbeTx{tx, c}, nil
}

type syncProbeTx struct {
	driver.Tx
	conn *syncProbeConn
}

func (tx syncProbeTx) Commit() error {
	level := tx.conn.level()
	tx.conn.inTx = false
	if tx.conn.probe.breakCommit && level == 2 {
		return errors.Join(errors.New("injected commit failure"), tx.Tx.Rollback())
	}
	err := tx.Tx.Commit()
	tx.conn.probe.note("commit %d", level)
	if tx.conn.probe.onCommit != nil {
		tx.conn.probe.onCommit()
	}
	return err
}

func (tx syncProbeTx) Rollback() error {
	tx.conn.inTx = false
	tx.conn.probe.note("rollback")
	return tx.Tx.Rollback()
}

// probeSync reopens the backend's database through the probe, with the
// production pragmas and the production single connection.
func probeSync(t *testing.T, b *backend) *syncProbe {
	t.Helper()
	probe := &syncProbe{}
	base := b.db.pool.Driver()
	if err := b.db.pool.Close(); err != nil {
		t.Fatal(err)
	}
	dsn := url.URL{Scheme: "file", Path: b.db.path,
		RawQuery: url.Values{"mode": {"rw"}, "_pragma": sharedConnectionPragmas}.Encode()}
	b.db.pool = sql.OpenDB(syncProbeConnector{base: base, dsn: dsn.String(), probe: probe})
	b.db.pool.SetMaxOpenConns(1)
	b.db.pool.SetMaxIdleConns(1)
	return probe
}

const (
	syncExpectation = "SELECT COALESCE(json_extract(transport_json,'$.phase'),'none') FROM valve_actuation_expectations"
	syncOpaque      = "SELECT json_extract(conditional_control_json,'$.opaque[0].phase') FROM valve_settings"
	syncPush        = "SELECT COALESCE(json_extract(transport_json,'$.phase'),'none') FROM valve_schedule_pushes WHERE push_id='sync-push'"
)

type syncPath struct {
	name  string
	phase string // reads the stored attempt
	send  func(context.Context, *backend) error
}

func syncDispatch(action string) func(context.Context, *backend) error {
	return func(ctx context.Context, b *backend) error {
		_, _, err := b.dispatchValve(ctx, valveDevice{eui: dispatchDevice}, "sync-"+action, action, 5, valveDispatchOptions{})
		return err
	}
}

func syncSetting(port float64, frame ...byte) func(context.Context, *backend) error {
	return func(ctx context.Context, b *backend) error {
		_, _, _, err := b.sendStregaSetting(ctx, dispatchDevice, "sync-owner", port, frame, nil)
		return err
	}
}

func syncPlanPush(ctx context.Context, b *backend) error {
	radio, err := openValveRadio()
	if err != nil {
		return err
	}
	defer radio.conn.Close()
	p := jsvalue.Property
	row := jsvalue.Obj(p("push_id", jsvalue.Str("sync-push")), p("fport", jsvalue.Num(14)),
		p("payload_hex", jsvalue.Str("01")), p("transport_json", jsvalue.Nil()))
	_, _, problem, claimErr, persistErr := enqueuePlanPushAttempt(ctx, b, radio, dispatchDevice, row)
	return errors.Join(problem, claimErr, persistErr)
}

// syncOpenings are the stock paths to a frame that may open the valve.
// Cloud, local, scheduled and one-time opens all pass through dispatchValve. The
// conditional due sender exists only in eventtrace builds; the call-site test
// below reads its source.
var syncOpenings = []syncPath{
	{"timed open", syncExpectation, syncDispatch(valveOpen)},
	{"timed close", syncOpaque, syncDispatch(valveTimedClose)},
	{"STREGA timed close", syncOpaque, syncSetting(2, 0x20, 30)},
	{"partial opening", syncOpaque, syncSetting(27, 0x31, 50)},
	{"flushing", syncOpaque, syncSetting(28, 0x31, 50)},
	{"flushing back to closed", syncOpaque, syncSetting(28, 0x30, 50)},
	{"settings frame on the open port", syncOpaque, syncSetting(1, 0x31)},
	{"plan push", syncPush, syncPlanPush},
}

var syncOthers = []syncPath{
	{"CLOSE", syncExpectation, syncDispatch(valveClose)},
	{"partial close", syncOpaque, syncSetting(27, 0x30, 50)},
	{"interval", syncOpaque, syncSetting(11, 0, 10, 0, 10)},
	{"magnet mode", syncOpaque, syncSetting(22, 0x31)},
}

func newSyncRig(t *testing.T) (*valveClockRig, *syncProbe) {
	t.Helper()
	r := newValveClockRig(t)
	historyRun(t, r.b, `INSERT INTO valve_schedule_pushes(push_id,device_eui,purpose,fport,payload_hex) VALUES('sync-push','`+dispatchDevice+`','WEEKDAY_PLAN',14,'01')`)
	probe := probeSync(t, r.b)
	r.radio.during = func() { probe.note("enqueue") }
	return r, probe
}

// Synced, then sent: the last commit before the enqueue runs under FULL, ends
// before the enqueue starts, and the connection is back at NORMAL by then.
func TestValveOpeningIsSyncedBeforeSend(t *testing.T) {
	for _, path := range syncOpenings {
		t.Run(path.name, func(t *testing.T) {
			r, probe := newSyncRig(t)
			// What another process would read from the database file while the
			// radio call is out.
			var stored string
			r.radio.during = func() {
				probe.note("enqueue")
				other, err := sql.Open(nodeTextDriver, "file:"+r.b.db.path+"?mode=ro")
				if err == nil {
					defer other.Close()
					err = other.QueryRow(path.phase).Scan(&stored)
				}
				if err != nil {
					t.Error(err)
				}
			}
			if err := path.send(t.Context(), r.b); err != nil {
				t.Fatal(err)
			}
			events := probe.take()
			at := slices.Index(events, "enqueue")
			want := []string{"set 2", "begin", "commit 2", "set 1", "enqueue"}
			if r.radio.sent() != 1 || at < len(want)-1 || !slices.Equal(events[at-len(want)+1:at+1], want) {
				t.Fatalf("frames %x, events %q, want the enqueue right after %q", r.radio.frames, events, want)
			}
			if stored != "ATTEMPTED" {
				t.Fatalf("stored phase at the enqueue: %q", stored)
			}
			if got := jwrDB(t, r.b, "PRAGMA synchronous"); got != "1" || probe.opened != 1 {
				t.Fatalf("synchronous %s after the send on connection %d", got, probe.opened)
			}
		})
	}
}

var syncFaults = map[string]func(*syncProbe){
	"pragma refused": func(p *syncProbe) { p.refuse = true },
	"pragma ignored": func(p *syncProbe) { p.ignore = true },
	"commit failed":  func(p *syncProbe) { p.breakCommit = true },
}

// Without the disk sync no opening leaves the gateway, and no attempt is stored.
func TestValveOpeningSyncFailureSendsNothing(t *testing.T) {
	for _, path := range syncOpenings {
		for fault, inject := range syncFaults {
			t.Run(path.name+"/"+fault, func(t *testing.T) {
				r, probe := newSyncRig(t)
				inject(probe)
				if err := path.send(t.Context(), r.b); err == nil {
					t.Fatal("the claim fault was not reported")
				}
				if events := probe.take(); r.radio.sent() != 0 || slices.Contains(events, "enqueue") {
					t.Fatalf("sent %x, events %q", r.radio.frames, events)
				}
				if got := jwrDB(t, r.b, "SELECT count(*) FROM ("+path.phase+")"); got != "0" {
					if phase := jwrDB(t, r.b, path.phase); phase != "none" {
						t.Fatalf("stored phase %q", phase)
					}
				}
				if got := jwrDB(t, r.b, "PRAGMA synchronous"); got != "1" {
					t.Fatalf("synchronous %s after the fault", got)
				}
			})
		}
	}
}

// A close or a setting neither waits for the disk nor fails with it.
func TestValveCloseIgnoresSyncFailure(t *testing.T) {
	for _, path := range syncOthers {
		for fault, inject := range syncFaults {
			t.Run(path.name+"/"+fault, func(t *testing.T) {
				r, probe := newSyncRig(t)
				inject(probe)
				if err := path.send(t.Context(), r.b); err != nil {
					t.Fatal(err)
				}
				events := probe.take()
				if r.radio.sent() != 1 || !slices.Contains(events, "commit 1") ||
					slices.ContainsFunc(events, func(e string) bool { return strings.HasPrefix(e, "set ") || e == "commit 2" }) {
					t.Fatalf("frames %x, events %q", r.radio.frames, events)
				}
				if got := jwrDB(t, r.b, path.phase); got != "ACCEPTED" {
					t.Fatalf("stored phase %q", got)
				}
			})
		}
	}
}

// The connection returns to NORMAL although the caller's context has ended.
func TestValveDurableTxRestoresAfterCancel(t *testing.T) {
	t.Run("after the commit", func(t *testing.T) {
		r, probe := newSyncRig(t)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		probe.onCommit = cancel
		tx, err := r.b.db.beginDurableTx(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if err := tx.Commit(); err != nil || ctx.Err() == nil {
			t.Fatal(err, ctx.Err())
		}
		if events := probe.take(); !slices.Equal(events, []string{"set 2", "begin", "commit 2", "set 1"}) {
			t.Fatalf("events %q", events)
		}
		if got := jwrDB(t, r.b, "PRAGMA synchronous"); got != "1" || probe.opened != 1 {
			t.Fatalf("synchronous %s on connection %d", got, probe.opened)
		}
	})
	// Here the claim cannot commit. The start or the commit reports it, and the
	// next statement runs at NORMAL, on this connection or a new one.
	t.Run("before the begin", func(t *testing.T) {
		r, probe := newSyncRig(t)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		probe.onFull = cancel
		tx, err := r.b.db.beginDurableTx(ctx)
		if err == nil {
			err = tx.Commit()
			tx.Rollback()
		}
		if err == nil || slices.Contains(probe.take(), "commit 2") {
			t.Fatal("a cancelled claim committed", err)
		}
		if got := jwrDB(t, r.b, "PRAGMA synchronous"); got != "1" {
			t.Fatalf("synchronous %s after the cancelled claim", got)
		}
	})
}

// When the reset fails, the opening is still sent, since its attempt is on disk,
// and the CLOSE after it does not inherit FULL.
func TestValveCloseAfterFailedRestore(t *testing.T) {
	r, probe := newSyncRig(t)
	probe.keepFull = true
	if err := syncDispatch(valveOpen)(t.Context(), r.b); err != nil || r.radio.sent() != 1 {
		t.Fatal(err, r.radio.sent())
	}
	probe.take()
	probe.breakCommit = true
	if err := syncDispatch(valveClose)(t.Context(), r.b); err != nil || r.radio.sent() != 2 {
		t.Fatal(err, r.radio.sent())
	}
	if events := probe.take(); slices.Contains(events, "commit 2") || probe.opened != 2 {
		t.Fatalf("events %q on connection %d", events, probe.opened)
	}
}

// durableOpeningSites are the calls that hand a frame to ChirpStack which may
// open a valve, as "file function callee", with the call before it that puts
// the attempt on disk.
var durableOpeningSites = map[string]string{
	"valve_transport.go backend.dispatchValve enqueueValveFrame":    "claimValveAttempt", // its CLOSE takes the ordinary commit
	"valve_opaque.go backend.dispatchValveOpaque enqueueValveFrame": "claimOpaqueValveOwner",
	"valve_plan_push.go enqueuePlanPushAttempt enqueueValveFrame":   "claimPlanPush",
	"conditional_due_eventtrace.go backend.sendDueOwner Enqueue":    "beginDurableTx",
}

// nonOpeningSites are the other calls, each with the reason it needs no sync.
var nonOpeningSites = map[string]string{
	"valve_transport.go valveRadio.enqueueValveFrame Enqueue":  "the shared sender; each of its callers is listed here",
	"valve_timers.go backend.syncValveClock enqueueValveFrame": "clock sync on FPort 12 or 13",
	"valve_cancel.go backend.cancelSelectedValve Enqueue": "puts flushed items back, never a timed open (valveIsQueuedOpen), " +
		"an open without an end (valveIsUnboundedQueueItem) or another frame that can open the valve (valveQueuedEffect)",
	"sdi12_deploy.go sdi12EnqueueRecipe Enqueue":            "SDI-12 commands to a DRAGINO_SDI12 probe",
	"radio_fieldtester.go fieldTesterRadio.enqueue Enqueue": "field tester reply on a RAK10701",
}

// sensorDownlinkSites build a ChirpStack downlink topic for the local broker,
// the other way to a device queue. Each names the type check that keeps a
// valve out.
var sensorDownlinkSites = map[string]string{
	"sensor_downlinks.go buildSensorDownlink command/down": "LSN50 and Kiwi commands: the local routes and the cloud dispatch " +
		"admit only DRAGINO_LSN50, or KIWI_SENSOR and TEKTELIC_CLOVER",
	"sdi12_identify.go backend.sdi12SendIdentify command/down": "Identify frame: sdi12TriggerIdentify admits only DRAGINO_SDI12",
	"lorain.go planLoRainConfigQuery command/down":             "configuration query: store admits only zoneRainLoRainType",
}

// enqueueSites adds each ChirpStack enqueue in file to found, by site, with its
// position, and each literal with the local broker's downlink topic. It counts selectors, not only calls, so a method value cannot hide
// a send. A gRPC connection reaches the same method through Invoke or
// NewStream, whatever expression names it, and through the method's full name.
func enqueueSites(name string, file *ast.File, found map[string][]token.Pos) {
	for _, decl := range file.Decls {
		owner := "package level"
		if fn, ok := decl.(*ast.FuncDecl); ok {
			owner = wiringFuncName(fn)
		}
		add := func(what string, at token.Pos) {
			site := name + " " + owner + " " + what
			found[site] = append(found[site], at)
		}
		ast.Inspect(decl, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.SelectorExpr:
				switch n.Sel.Name {
				case "Enqueue", "enqueueValveFrame", "Invoke", "NewStream", "DeviceService_Enqueue_FullMethodName":
					add(n.Sel.Name, n.Sel.Pos())
				}
			case *ast.BasicLit:
				if n.Kind == token.STRING && strings.Contains(n.Value, "DeviceService/Enqueue") {
					add("method name", n.Pos())
				}
				if n.Kind == token.STRING && strings.Contains(n.Value, "command/down") {
					add("command/down", n.Pos())
				}
			}
			return true
		})
	}
}

var enqueueTables = []map[string]string{durableOpeningSites, nonOpeningSites, sensorDownlinkSites}

// unclassifiedEnqueues names each site that is not in exactly one table once.
func unclassifiedEnqueues(found map[string][]token.Pos) (problems []string) {
	for _, site := range slices.Sorted(maps.Keys(found)) {
		tables := 0
		for _, table := range enqueueTables {
			if _, ok := table[site]; ok {
				tables++
			}
		}
		if tables != 1 || len(found[site]) != 1 {
			problems = append(problems, fmt.Sprintf("%s: %d uses, in %d tables; list each enqueue in exactly one table once",
				site, len(found[site]), tables))
		}
	}
	return problems
}

// The negative control of TestEveryValveEnqueueSiteClassified: each way to
// reach the enqueue that is not in a table is reported, and other calls on the
// same client are not.
func TestEnqueueScannerFindsUnclassifiedSends(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		want       []string
	}{
		{"generated client", `client.Enqueue(ctx, req)`, []string{"Enqueue"}},
		{"method value", `send := client.Enqueue; send(ctx, req)`, []string{"Enqueue"}},
		{"shared sender", `radio.enqueueValveFrame(ctx, eui, frame)`, []string{"enqueueValveFrame"}},
		{"Invoke with the method", `conn.Invoke(ctx, "/api.DeviceService/Enqueue", req, resp)`, []string{"Invoke", "method name"}},
		{"Invoke with the constant", `conn.Invoke(ctx, api.DeviceService_Enqueue_FullMethodName, req, resp)`,
			[]string{"DeviceService_Enqueue_FullMethodName", "Invoke"}},
		{"Invoke with a variable", `conn.Invoke(ctx, method, req, resp)`, []string{"Invoke"}},
		{"Invoke as a value", `call := conn.Invoke; call(ctx, method, req, resp)`, []string{"Invoke"}},
		{"stream", `conn.NewStream(ctx, desc, method)`, []string{"NewStream"}},
		{"local broker topic", `b.ingest.Publish("application/"+app+"/device/"+eui+"/command/down", frame)`, []string{"command/down"}},
		{"local broker topic as a format", `b.ingest.Publish(fmt.Sprintf("application/%s/device/%s/command/down", app, eui), frame)`, []string{"command/down"}},
		{"uplink topic", `b.ingest.Subscribe("application/+/device/+/event/up")`, nil},
		{"queue read and flush", `client.GetQueue(ctx, req); client.FlushQueue(ctx, req)`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file, err := parser.ParseFile(token.NewFileSet(), "synthetic.go", "package main\nfunc send() { "+tc.body+" }", parser.SkipObjectResolution)
			if err != nil {
				t.Fatal(err)
			}
			found := map[string][]token.Pos{}
			enqueueSites("synthetic.go", file, found)
			var want []string
			for _, what := range tc.want {
				want = append(want, "synthetic.go send "+what)
			}
			if got := slices.Sorted(maps.Keys(found)); !slices.Equal(got, want) {
				t.Fatalf("found %q, want %q", got, want)
			}
			if problems := unclassifiedEnqueues(found); len(problems) != len(want) {
				t.Fatalf("problems %q, want one for each of %q", problems, want)
			}
		})
	}
}

// Every ChirpStack enqueue and downlink topic in the package, eventtrace files
// included, is in one of the three tables. A new one fails here until it is classified.
func TestEveryValveEnqueueSiteClassified(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	found := map[string][]token.Pos{}
	funcs := map[string]*ast.FuncDecl{}
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range file.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok {
				funcs[fn.Name.Name] = fn
				funcs[name+" "+wiringFuncName(fn)] = fn
			}
		}
		enqueueSites(name, file, found)
	}
	for _, problem := range unclassifiedEnqueues(found) {
		t.Error(problem)
	}
	for _, table := range enqueueTables {
		for site, note := range table {
			if len(found[site]) == 0 || note == "" {
				t.Errorf("stale or unexplained entry %q", site)
			}
		}
	}
	// calls returns the positions of the named calls in fn.
	calls := func(fn *ast.FuncDecl, names ...string) (at []token.Pos) {
		ast.Inspect(fn, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok {
				switch f := call.Fun.(type) {
				case *ast.Ident:
					if slices.Contains(names, f.Name) {
						at = append(at, call.Pos())
					}
				case *ast.SelectorExpr:
					if slices.Contains(names, f.Sel.Name) {
						at = append(at, call.Pos())
					}
				}
			}
			return true
		})
		return at
	}
	if len(calls(funcs["beginValveClaim"], "beginDurableTx")) != 1 {
		t.Error("beginValveClaim does not start the durable transaction")
	}
	for site, claim := range durableOpeningSites {
		fn := funcs[strings.Join(strings.Fields(site)[:2], " ")]
		if fn == nil || len(found[site]) == 0 {
			continue // reported above
		}
		send := found[site][0]
		claims := calls(fn, claim)
		if len(claims) != 1 || claims[0] >= send {
			t.Errorf("%s: want one %s before the enqueue", site, claim)
			continue
		}
		if claim != "beginDurableTx" && len(calls(funcs[claim], "beginDurableTx", "beginValveClaim")) != 1 {
			t.Errorf("%s: %s is not durable", site, claim)
		}
		for _, at := range calls(fn, "BeginTx", "ExecContext", "withImmediateTx") {
			if at > claims[0] && at < send {
				t.Errorf("%s: another write at %s lies between the durable claim and the enqueue", site, fset.Position(at))
			}
		}
	}
}
