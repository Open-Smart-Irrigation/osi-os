package main

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"osi-edge/internal/noderoots"
)

// weatherResolverBelt replaces the process resolver for one test: every
// lookup that reaches it is counted and refused. The guard never resolves,
// so the count must stay 0.
func weatherResolverBelt(t *testing.T) *atomic.Int64 {
	t.Helper()
	var lookups atomic.Int64
	previous := net.DefaultResolver
	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(context.Context, string, string) (net.Conn, error) {
		lookups.Add(1)
		return nil, errors.New("weather test resolver belt: refused")
	}}
	t.Cleanup(func() { net.DefaultResolver = previous })
	return &lookups
}

// weatherCountingListener accepts and closes connections on literal
// loopback, counting them.
func weatherCountingListener(t *testing.T) (net.Listener, func() int64) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var accepted atomic.Int64
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			conn.Close()
		}
	}()
	t.Cleanup(func() { ln.Close(); <-done })
	return ln, func() int64 { return accepted.Load() }
}

func weatherTestClock() func() time.Time {
	var mu sync.Mutex
	at := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	return func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		at = at.Add(time.Millisecond)
		return at
	}
}

type weatherGuardLine struct {
	Event   string              `json:"event"`
	T       int64               `json:"t"`
	Pid     int                 `json:"pid"`
	Reason  *string             `json:"reason"`
	Target  *string             `json:"target"`
	Refusal *string             `json:"refusal"`
	Counts  *weatherGuardCounts `json:"counts"`
	Seq     uint64              `json:"seq"`
	Network string              `json:"network"`
	Address string              `json:"address"`
	Outcome string              `json:"outcome"`
	To      string              `json:"to"`
	OK      *bool               `json:"ok"`
	Error   string              `json:"error"`
}

func readWeatherGuardLog(t *testing.T, root string) []weatherGuardLine {
	t.Helper()
	file, err := os.Open(filepath.Join(root, weatherGuardLogName))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	var lines []weatherGuardLine
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		var line weatherGuardLine
		if err := json.Unmarshal(scanner.Bytes(), &line); err != nil {
			t.Fatalf("guard log line %q: %v", scanner.Text(), err)
		}
		lines = append(lines, line)
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	return lines
}

// checkWeatherGuardLog checks completeness: one install line first with
// zero counts, one exit line last, attempt seqs 1..n in order, one result
// per mapped attempt, and exit totals equal to the lines.
func checkWeatherGuardLog(t *testing.T, lines []weatherGuardLine) weatherGuardCounts {
	t.Helper()
	if len(lines) < 2 || lines[0].Event != "install" || lines[len(lines)-1].Event != "exit" {
		t.Fatalf("guard log must run from install to exit: %+v", lines)
	}
	if *lines[0].Counts != (weatherGuardCounts{}) || lines[0].Pid != os.Getpid() || lines[len(lines)-1].Pid != os.Getpid() {
		t.Fatalf("install or exit line: %+v %+v", lines[0], lines[len(lines)-1])
	}
	var got weatherGuardCounts
	mapped := map[uint64]bool{}
	for _, line := range lines[1 : len(lines)-1] {
		switch line.Event {
		case "attempt":
			got.Attempts++
			if line.Seq != got.Attempts {
				t.Fatalf("attempt seq %d, want %d", line.Seq, got.Attempts)
			}
			switch line.Outcome {
			case "mapped":
				got.Mapped++
				mapped[line.Seq] = true
			case "refused":
				got.Refused++
			default:
				t.Fatalf("attempt outcome %q", line.Outcome)
			}
		case "result":
			if !mapped[line.Seq] {
				t.Fatalf("result for seq %d without a mapped attempt", line.Seq)
			}
			delete(mapped, line.Seq)
			if *line.OK {
				got.Connected++
			} else {
				got.Failed++
			}
		default:
			t.Fatalf("unexpected line %+v", line)
		}
	}
	if len(mapped) != 0 {
		t.Fatalf("mapped attempts without a result: %v", mapped)
	}
	if exit := *lines[len(lines)-1].Counts; exit != got {
		t.Fatalf("exit totals %+v, lines give %+v", exit, got)
	}
	return got
}

// The device construction: no root, no hooks, not a test binary. Nothing is
// dialled here.
func TestWeatherStockConstruction(t *testing.T) {
	for _, test := range []struct {
		hooks, inTest bool
		root, want    string
	}{
		{false, false, "", ""},
		{false, true, "", "go test binary"},
		{true, false, "", "test hooks"},
		{false, false, "/tmp/x", "alternate data root"},
		{true, true, "/tmp/x", "go test binary"},
	} {
		if got := weatherGuardReason(test.hooks, test.inTest, test.root); got != test.want {
			t.Errorf("weatherGuardReason(%v, %v, %q) = %q, want %q", test.hooks, test.inTest, test.root, got, test.want)
		}
	}
	reads := 0
	rt, guard := newWeatherHTTP(false, false, "", func() string { reads++; return "127.0.0.1:9" })
	if guard != nil || rt.guard != nil {
		t.Fatal("a device got the guard")
	}
	if reads != 0 {
		t.Fatalf("the stock construction read the test target %d times", reads)
	}
	transport := rt.transport
	if transport.Proxy != nil {
		t.Error("stock transport has a proxy function")
	}
	if transport.DialContext == nil {
		t.Error("stock transport has no dialer")
	}
	if transport.ForceAttemptHTTP2 || transport.TLSNextProto != nil {
		t.Error("stock transport may negotiate HTTP/2")
	}
	if !transport.DisableCompression {
		t.Error("stock transport asks for compressed bodies")
	}
	if transport.TLSHandshakeTimeout != weatherDeadline {
		t.Errorf("stock transport TLS handshake timeout %v, want %v", transport.TLSHandshakeTimeout, weatherDeadline)
	}
	tlsConfig := transport.TLSClientConfig
	if tlsConfig == nil || tlsConfig.RootCAs == nil || !tlsConfig.RootCAs.Equal(noderoots.Pool()) {
		t.Error("stock transport does not verify against the Node roots")
	}
	if tlsConfig.ServerName != "" || tlsConfig.InsecureSkipVerify || tlsConfig.VerifyPeerCertificate != nil || tlsConfig.VerifyConnection != nil {
		t.Error("stock transport changes the server name or verification")
	}
	// http.Transport.RoundTrip returns a redirect as it is; following one
	// needs an http.Client, which the weather code never builds.
	var _ http.RoundTripper = rt
}

// OSI_EDGE_TEST_WEATHER_ADDR is read once, and only under test hooks or an
// alternate data root. A test binary without either gets a guard with no
// target and no log, which refuses every dial.
func TestWeatherTargetReadOnlyUnderSignals(t *testing.T) {
	lookups := weatherResolverBelt(t)
	ln, accepted := weatherCountingListener(t)
	for _, test := range []struct {
		name          string
		hooks, inTest bool
		root          bool
		reads         int
		guard         bool
		refusal       string
	}{
		{"device", false, false, false, 0, false, ""},
		{"test binary alone", false, true, false, 0, true, "no alternate data root"},
		{"hooks", true, false, false, 1, true, "no alternate data root"},
		{"root", false, false, true, 1, true, ""},
		{"test binary with root", false, true, true, 1, true, ""},
		{"hooks and root", true, false, true, 1, true, ""},
	} {
		root := ""
		if test.root {
			root = t.TempDir()
		}
		reads := 0
		rt, guard := newWeatherHTTP(test.hooks, test.inTest, root, func() string { reads++; return ln.Addr().String() })
		if reads != test.reads || (guard != nil) != test.guard || rt.guard != guard {
			t.Fatalf("%s: %d reads, guard %v; want %d reads, guard %v", test.name, reads, guard != nil, test.reads, test.guard)
		}
		if guard == nil {
			continue
		}
		guard.mu.Lock()
		refusal, target := guard.refusal, guard.target
		guard.mu.Unlock()
		if (test.refusal == "" && refusal != "") || !strings.Contains(refusal, test.refusal) {
			t.Fatalf("%s: refusal %q, want %q", test.name, refusal, test.refusal)
		}
		if test.refusal == "" && target != ln.Addr().String() {
			t.Fatalf("%s: target %q", test.name, target)
		}
		guard.close()
		if test.root {
			checkWeatherGuardLog(t, readWeatherGuardLog(t, root))
		}
	}
	// A test binary alone never reads the variable, so it cannot be steered
	// even when the variable is set.
	t.Setenv("OSI_EDGE_TEST_WEATHER_ADDR", ln.Addr().String())
	rt, guard := newWeatherHTTP(false, true, "", func() string { return os.Getenv("OSI_EDGE_TEST_WEATHER_ADDR") })
	request, _ := http.NewRequest(http.MethodGet, "https://api.open-meteo.com/v1/forecast", nil)
	var refusal errWeatherGuard
	if _, err := rt.RoundTrip(request); !errors.As(err, &refusal) {
		t.Fatalf("test binary alone: %v, want a guard refusal", err)
	}
	guard.close()
	if snap := guard.snapshot(); snap != (weatherGuardCounts{Attempts: 1, Refused: 1}) {
		t.Fatalf("test binary alone: counts %+v", snap)
	}
	time.Sleep(50 * time.Millisecond)
	if accepted() != 0 || lookups.Load() != 0 {
		t.Fatalf("accepted %d, lookups %d", accepted(), lookups.Load())
	}
}

// Only 127.0.0.1:port and [::1]:port, port 1-65535 in canonical form.
func TestWeatherGuardTargetForms(t *testing.T) {
	for _, target := range []string{"127.0.0.1:1", "127.0.0.1:65535", "[::1]:443", "[::1]:9"} {
		if got, err := weatherGuardTarget(target); err != nil || got != target {
			t.Errorf("%q: %q %v, want accepted", target, got, err)
		}
	}
	for _, target := range []string{
		"", "127.0.0.2:9", "127.1:9", "127.000.000.001:9", "0x7f.0.0.1:9", "2130706433:9", "0177.0.0.1:9",
		"[::ffff:127.0.0.1]:9", "[0:0:0:0:0:0:0:1]:9", "[::0001]:9", "::1:9", "[::1%lo]:9", "localhost:9",
		"localhost.localdomain:9", "127.0.0.1", "[::1]", "127.0.0.1:", "127.0.0.1:0", "127.0.0.1:65536",
		"127.0.0.1:09", "127.0.0.1:+9", "127.0.0.1:-9", "127.0.0.1:9 ", " 127.0.0.1:9", "127.0.0.1:9/", "0.0.0.0:9",
		"192.0.2.1:443", "api.open-meteo.com:443",
	} {
		if got, err := weatherGuardTarget(target); err == nil {
			t.Errorf("%q accepted as %q", target, got)
		}
	}
}

// The dialer sees host:port only, so plain http to port 443 of a pinned host
// would reach the same address as the pinned https origin. RoundTrip refuses
// every request that is not exactly one of the two https origins before the
// transport runs: no dial, no lookup. The same check runs without a guard.
func TestWeatherRequestOriginGate(t *testing.T) {
	lookups := weatherResolverBelt(t)
	ln, accepted := weatherCountingListener(t)
	root := t.TempDir()
	guard := installWeatherGuard("test hooks", root, ln.Addr().String(), weatherTestClock())
	var stockDials atomic.Int64
	stockDial := func(context.Context, string, string) (net.Conn, error) {
		stockDials.Add(1)
		return nil, errors.New("weather test stock dial: refused")
	}
	gates := map[string]*weatherRoundTripper{
		"guarded": {transport: newWeatherTransport(noderoots.Pool(), guard.dial), guard: guard},
		"stock":   {transport: newWeatherTransport(noderoots.Pool(), stockDial)},
	}
	refused := []struct{ url, host, origin string }{
		{"http://api.open-meteo.com:443/v1/forecast", "", "http://api.open-meteo.com:443"},
		{"http://data.geo.admin.ch:443/x.csv", "", "http://data.geo.admin.ch:443"},
		{"http://api.open-meteo.com/v1/forecast", "", "http://api.open-meteo.com"},
		{"https://api.open-meteo.com:443/v1/forecast", "", "https://api.open-meteo.com:443"},
		{"https://api.open-meteo.com:8443/v1/forecast", "", "https://api.open-meteo.com:8443"},
		{"https://user@api.open-meteo.com/v1/forecast", "", "https://api.open-meteo.com"},
		{"https://API.open-meteo.com/v1/forecast", "", "https://API.open-meteo.com"},
		{"https://archive-api.open-meteo.com/v1/archive", "", "https://archive-api.open-meteo.com"},
		{"https://example.invalid/", "", "https://example.invalid"},
		{"https://127.0.0.1/", "", "https://127.0.0.1"},
		{"https://api.open-meteo.com/v1/forecast", "example.invalid", "https://api.open-meteo.com"},
	}
	for name, gate := range gates {
		for _, r := range refused {
			closed := false
			request, err := http.NewRequest(http.MethodPost, r.url, weatherClosingBody{&closed})
			if err != nil {
				t.Fatal(err)
			}
			request.Host = r.host
			response, err := gate.RoundTrip(request)
			want := "weather request refused: not a pinned https origin: " + r.origin
			if response != nil || err == nil || err.Error() != want {
				t.Fatalf("%s %s: %v %v, want %q", name, r.url, response, err, want)
			}
			if !closed {
				t.Fatalf("%s %s: request body not closed", name, r.url)
			}
		}
	}
	guard.close()
	time.Sleep(50 * time.Millisecond)
	if accepted() != 0 || stockDials.Load() != 0 || lookups.Load() != 0 {
		t.Fatalf("refused requests dialled %d (guard) and %d (stock) times and resolved %d names", accepted(), stockDials.Load(), lookups.Load())
	}
	lines := readWeatherGuardLog(t, root)
	n := uint64(len(refused))
	if got := checkWeatherGuardLog(t, lines); got != (weatherGuardCounts{Attempts: n, Refused: n}) {
		t.Fatalf("counts %+v", got)
	}
	for _, line := range lines[1 : len(lines)-1] {
		if line.Network != "request" || line.Outcome != "refused" || line.To != "" || (line.Reason != nil && strings.Contains(*line.Reason, "/v1/")) {
			t.Fatalf("request line %+v", line)
		}
	}
}

// weatherClosingBody records that RoundTrip closed the request body.
type weatherClosingBody struct{ closed *bool }

func (weatherClosingBody) Read([]byte) (int, error) { return 0, io.EOF }
func (b weatherClosingBody) Close() error           { *b.closed = true; return nil }

// The only production construction, once in runActive, before the timers.
func TestWeatherGuardChosenOnceBeforeTimers(t *testing.T) {
	fset := token.NewFileSet()
	calls := map[string]map[string]int{} // callee -> file -> calls
	dialers := 0
	assigned := map[string]int{}
	var mainSource string
	targetLiterals := 0
	lazyRead := 0
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		data, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		if name == "main.go" {
			mainSource = string(data)
		}
		targetLiterals += strings.Count(string(data), `"OSI_EDGE_TEST_WEATHER_ADDR"`)
		file, err := parser.ParseFile(fset, name, data, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.CallExpr:
				if id, ok := n.Fun.(*ast.Ident); ok {
					switch id.Name {
					case "newWeatherHTTP", "installWeatherGuard", "newWeatherTransport":
						if calls[id.Name] == nil {
							calls[id.Name] = map[string]int{}
						}
						calls[id.Name][name]++
						if id.Name == "newWeatherHTTP" && weatherLazyTargetRead(n) {
							lazyRead++
						}
					}
				}
			case *ast.SelectorExpr:
				if x, ok := n.X.(*ast.Ident); ok && x.Name == "net" && n.Sel.Name == "Dialer" && name == "weather_transport.go" {
					dialers++
				}
			case *ast.AssignStmt:
				for _, lhs := range n.Lhs {
					if sel, ok := lhs.(*ast.SelectorExpr); ok && (sel.Sel.Name == "weatherHTTP" || sel.Sel.Name == "weatherGuard") {
						assigned[name+" "+sel.Sel.Name]++
					}
				}
			case *ast.KeyValueExpr:
				if key, ok := n.Key.(*ast.Ident); ok && (key.Name == "weatherHTTP" || key.Name == "weatherGuard") {
					assigned[name+" "+key.Name+" literal"]++
				}
			}
			return true
		})
	}
	want := map[string]map[string]int{
		"newWeatherHTTP":      {"main.go": 1},
		"installWeatherGuard": {"weather_transport.go": 1},
		"newWeatherTransport": {"weather_transport.go": 2, "forecast_transport.go": 1},
	}
	for callee, files := range want {
		if len(calls[callee]) != len(files) {
			t.Errorf("%s called from %v, want %v", callee, calls[callee], files)
		}
		for file, n := range files {
			if calls[callee][file] != n {
				t.Errorf("%s called from %v, want %v", callee, calls[callee], files)
			}
		}
	}
	if targetLiterals != 1 || lazyRead != 1 {
		t.Errorf("OSI_EDGE_TEST_WEATHER_ADDR named %d times, lazily read by newWeatherHTTP %d times; want 1 and 1", targetLiterals, lazyRead)
	}
	if dialers != 2 {
		t.Errorf("weather_transport.go names net.Dialer %d times, want 2 (stock, guard target)", dialers)
	}
	if len(assigned) != 2 || assigned["main.go weatherHTTP"] != 1 || assigned["main.go weatherGuard"] != 1 {
		t.Errorf("weatherHTTP and weatherGuard assignments %v, want one each in main.go", assigned)
	}
	if strings.Count(mainSource, "defer b.weatherGuard.close()") != 1 {
		t.Error("runActive must defer the guard's exit line once")
	}
	construct := strings.Index(mainSource, "newWeatherHTTP(")
	timers := strings.Index(mainSource, "b.startTimers(ctx)")
	backend := strings.Index(mainSource, "b := &backend{")
	if backend < 0 || construct < backend || timers < construct {
		t.Errorf("newWeatherHTTP must follow the backend and precede startTimers: backend %d, construct %d, timers %d", backend, construct, timers)
	}
}

// weatherLazyTargetRead is true when the call's last argument is exactly
// func() string { return os.Getenv("OSI_EDGE_TEST_WEATHER_ADDR") }.
func weatherLazyTargetRead(call *ast.CallExpr) bool {
	if len(call.Args) != 4 {
		return false
	}
	fn, ok := call.Args[3].(*ast.FuncLit)
	if !ok || len(fn.Type.Params.List) != 0 || fn.Type.Results == nil || len(fn.Type.Results.List) != 1 || len(fn.Body.List) != 1 {
		return false
	}
	ret, ok := fn.Body.List[0].(*ast.ReturnStmt)
	if !ok || len(ret.Results) != 1 {
		return false
	}
	get, ok := ret.Results[0].(*ast.CallExpr)
	if !ok || len(get.Args) != 1 {
		return false
	}
	sel, ok := get.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	lit, isLit := get.Args[0].(*ast.BasicLit)
	pkg, isPkg := sel.X.(*ast.Ident)
	return isLit && isPkg && pkg.Name == "os" && sel.Sel.Name == "Getenv" && lit.Value == `"OSI_EDGE_TEST_WEATHER_ADDR"`
}

func TestWeatherGuardMapsOnlyPinnedOrigins(t *testing.T) {
	lookups := weatherResolverBelt(t)
	ln, accepted := weatherCountingListener(t)
	root := t.TempDir()
	guard := installWeatherGuard("go test binary", root, ln.Addr().String(), weatherTestClock())
	ctx := context.Background()
	for _, origin := range []string{"api.open-meteo.com:443", "data.geo.admin.ch:443"} {
		conn, err := guard.dial(ctx, "tcp", origin)
		if err != nil {
			t.Fatalf("%s: %v", origin, err)
		}
		conn.Close()
	}
	refused := []struct{ network, address string }{
		{"tcp", "api.open-meteo.com:80"},
		{"tcp", "api.open-meteo.com:8443"},
		{"tcp", "API.open-meteo.com:443"},
		{"tcp", "data.geo.admin.ch.:443"},
		{"tcp", "archive-api.open-meteo.com:443"},
		{"tcp", "example.invalid:443"},
		{"tcp", "127.0.0.1:443"},
		{"tcp", "[::1]:443"},
		{"tcp", ln.Addr().String()},
		{"udp", "api.open-meteo.com:443"},
	}
	for _, r := range refused {
		conn, err := guard.dial(ctx, r.network, r.address)
		var refusal errWeatherGuard
		if conn != nil || !errors.As(err, &refusal) {
			t.Fatalf("%s %s: conn %v err %v, want a guard refusal", r.network, r.address, conn, err)
		}
	}
	guard.close()
	if conn, err := guard.dial(ctx, "tcp", "api.open-meteo.com:443"); conn != nil || err == nil || !strings.Contains(err.Error(), "guard closed") {
		t.Fatalf("dial after close: %v %v", conn, err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for accepted() < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	if accepted() != 2 {
		t.Fatalf("loopback target accepted %d connections, want 2", accepted())
	}
	if lookups.Load() != 0 {
		t.Fatalf("%d name lookups reached the resolver", lookups.Load())
	}
	lines := readWeatherGuardLog(t, root)
	got := checkWeatherGuardLog(t, lines)
	want := weatherGuardCounts{Attempts: 2 + uint64(len(refused)), Mapped: 2, Refused: uint64(len(refused)), Connected: 2}
	if got != want {
		t.Fatalf("counts %+v, want %+v", got, want)
	}
	if lines[0].Target == nil || *lines[0].Target != ln.Addr().String() || lines[0].Refusal != nil || *lines[0].Reason != "go test binary" {
		t.Fatalf("install line %+v", lines[0])
	}
	for _, line := range lines {
		if line.Event == "attempt" && line.Outcome == "mapped" && (line.To != ln.Addr().String() || !weatherOrigins[line.Address]) {
			t.Fatalf("mapped line %+v", line)
		}
	}
	// The closed guard's attempt is counted, not written: the log is closed.
	if snap := guard.snapshot(); snap.Attempts != want.Attempts+1 || snap.Refused != want.Refused+1 {
		t.Fatalf("snapshot after close %+v", snap)
	}
}

func TestWeatherGuardFailsClosed(t *testing.T) {
	lookups := weatherResolverBelt(t)
	ln, accepted := weatherCountingListener(t)
	good := ln.Addr().String()
	dir := t.TempDir()
	symlinked := t.TempDir()
	if err := os.Symlink(filepath.Join(dir, "elsewhere"), filepath.Join(symlinked, weatherGuardLogName)); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name, root, target, refusal string
		logged                      bool
	}{
		{"no root", "", good, "no alternate data root", false},
		{"relative root", "relative/root", good, "alternate data root is not absolute", false},
		{"missing root", filepath.Join(dir, "missing"), good, "alternate data root:", false},
		{"symlinked log", symlinked, good, "guard log:", false},
		{"no target", t.TempDir(), "", "no loopback target", true},
		{"name target", t.TempDir(), "localhost:" + strings.Split(good, ":")[1], "invalid loopback target", true},
		{"remote target", t.TempDir(), "192.0.2.1:443", "invalid loopback target", true},
		{"port 0", t.TempDir(), "127.0.0.1:0", "invalid loopback target", true},
		{"port too big", t.TempDir(), "127.0.0.1:65536", "invalid loopback target", true},
		{"padded port", t.TempDir(), "127.0.0.1:0" + strings.Split(good, ":")[1], "invalid loopback target", true},
		{"no port", t.TempDir(), "127.0.0.1", "invalid loopback target", true},
		{"other 127/8", t.TempDir(), "127.0.0.2:" + strings.Split(good, ":")[1], "invalid loopback target", true},
		{"short form", t.TempDir(), "127.1:" + strings.Split(good, ":")[1], "invalid loopback target", true},
		{"mapped form", t.TempDir(), "[::ffff:127.0.0.1]:" + strings.Split(good, ":")[1], "invalid loopback target", true},
		{"expanded form", t.TempDir(), "[0:0:0:0:0:0:0:1]:" + strings.Split(good, ":")[1], "invalid loopback target", true},
	} {
		guard := installWeatherGuard("test hooks", test.root, test.target, weatherTestClock())
		for _, origin := range []string{"api.open-meteo.com:443", "data.geo.admin.ch:443", "example.invalid:443"} {
			conn, err := guard.dial(context.Background(), "tcp", origin)
			if conn != nil || err == nil {
				t.Fatalf("%s: %s dialled", test.name, origin)
			}
			if origin != "example.invalid:443" && !strings.Contains(err.Error(), test.refusal) {
				t.Fatalf("%s: %s refused with %v, want %q", test.name, origin, err, test.refusal)
			}
		}
		guard.close()
		if snap := guard.snapshot(); snap.Attempts != 3 || snap.Refused != 3 || snap.Mapped != 0 {
			t.Fatalf("%s: counts %+v", test.name, snap)
		}
		if test.logged {
			lines := readWeatherGuardLog(t, test.root)
			checkWeatherGuardLog(t, lines)
			if lines[0].Refusal == nil || !strings.Contains(*lines[0].Refusal, test.refusal) || lines[0].Target != nil {
				t.Fatalf("%s: install line %+v", test.name, lines[0])
			}
		} else if test.root != "" && filepath.IsAbs(test.root) {
			if _, err := os.Lstat(filepath.Join(dir, "elsewhere")); err == nil {
				t.Fatalf("%s: the guard wrote through a symbolic link", test.name)
			}
		}
	}
	time.Sleep(50 * time.Millisecond)
	if accepted() != 0 || lookups.Load() != 0 {
		t.Fatalf("a refused guard dialled %d times and resolved %d names", accepted(), lookups.Load())
	}
}

// An idle run still has its install and exit lines, both at zero.
func TestWeatherGuardIdleRun(t *testing.T) {
	root := t.TempDir()
	guard := installWeatherGuard("alternate data root", root, "127.0.0.1:9", weatherTestClock())
	guard.close()
	guard.close()
	lines := readWeatherGuardLog(t, root)
	if len(lines) != 2 {
		t.Fatalf("idle log has %d lines", len(lines))
	}
	if got := checkWeatherGuardLog(t, lines); got != (weatherGuardCounts{}) {
		t.Fatalf("idle counts %+v", got)
	}
}

func TestWeatherGuardConcurrentAttempts(t *testing.T) {
	lookups := weatherResolverBelt(t)
	ln, accepted := weatherCountingListener(t)
	root := t.TempDir()
	guard := installWeatherGuard("go test binary", root, ln.Addr().String(), weatherTestClock())
	var wg sync.WaitGroup
	for i := range 40 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			address := "api.open-meteo.com:443"
			switch i % 4 {
			case 1:
				address = "data.geo.admin.ch:443"
			case 2:
				address = "example.invalid:443"
			case 3:
				address = "api.open-meteo.com:80"
			}
			if conn, err := guard.dial(context.Background(), "tcp", address); err == nil {
				conn.Close()
			}
		}()
	}
	wg.Wait()
	guard.close()
	got := checkWeatherGuardLog(t, readWeatherGuardLog(t, root))
	if got != (weatherGuardCounts{Attempts: 40, Mapped: 20, Refused: 20, Connected: 20}) {
		t.Fatalf("counts %+v", got)
	}
	deadline := time.Now().Add(5 * time.Second)
	for accepted() < 20 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if accepted() != 20 || lookups.Load() != 0 {
		t.Fatalf("accepted %d, lookups %d", accepted(), lookups.Load())
	}
}

// weatherTestCA is a synthetic CA and a leaf for both provider names and any
// others given.
func weatherTestCA(t *testing.T, names ...string) (*x509.CertPool, tls.Certificate) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	caTemplate := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "osi 11c synthetic test CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	ca, _ := x509.ParseCertificate(caDER)
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leafTemplate := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "api.open-meteo.com"},
		DNSNames: append([]string{"api.open-meteo.com", "data.geo.admin.ch"}, names...), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTemplate, ca, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(ca)
	return pool, tls.Certificate{Certificate: [][]byte{leafDER}, PrivateKey: leafKey}
}

// TLS keeps the request's host as the server name and verifies against the
// pool given; a redirect comes back as it is; the Node roots refuse the
// synthetic certificate, as the sealed binary will.
func TestWeatherGuardTLSNameTrustAndRedirect(t *testing.T) {
	lookups := weatherResolverBelt(t)
	pool, leaf := weatherTestCA(t)
	var mu sync.Mutex
	var names, paths []string
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.Host+r.URL.RequestURI()+" "+r.Proto)
		mu.Unlock()
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "https://example.invalid/next", http.StatusFound)
			return
		}
		io.WriteString(w, "synthetic")
	}))
	server.TLS = &tls.Config{Certificates: []tls.Certificate{leaf}, GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
		mu.Lock()
		names = append(names, hello.ServerName)
		mu.Unlock()
		return nil, nil
	}}
	server.StartTLS()
	defer server.Close()
	target := strings.TrimPrefix(server.URL, "https://")
	root := t.TempDir()
	guard := installWeatherGuard("go test binary", root, target, weatherTestClock())
	syntheticTransport := newWeatherTransport(pool, guard.dial)
	synthetic := &weatherRoundTripper{transport: syntheticTransport, guard: guard}
	get := func(transport http.RoundTripper, url string) (*http.Response, error) {
		request, err := http.NewRequest(http.MethodGet, url, nil)
		if err != nil {
			t.Fatal(err)
		}
		response, err := transport.RoundTrip(request)
		if err == nil {
			io.Copy(io.Discard, response.Body)
			response.Body.Close()
		}
		return response, err
	}
	for _, url := range []string{
		"https://api.open-meteo.com/v1/forecast?latitude=46.5&longitude=7.5&forecast_hours=1",
		"https://data.geo.admin.ch/ch.meteoschweiz.ogd-smn/ogd-smn_meta_stations.csv",
	} {
		response, err := get(synthetic, url)
		if err != nil || response.StatusCode != 200 {
			t.Fatalf("%s: %v %v", url, response, err)
		}
	}
	response, err := get(synthetic, "https://api.open-meteo.com/redirect")
	if err != nil || response.StatusCode != http.StatusFound || response.Header.Get("Location") != "https://example.invalid/next" {
		t.Fatalf("redirect: %v %v", response, err)
	}
	for _, url := range []string{"https://api.open-meteo.com:8443/v1/forecast", "https://example.invalid/", "http://api.open-meteo.com:443/v1/forecast"} {
		if _, err := get(synthetic, url); err == nil || !strings.HasPrefix(err.Error(), "weather request refused: ") {
			t.Fatalf("%s: %v, want a request refusal", url, err)
		}
	}
	// Under the gate, the dialer still refuses what is not a pinned origin.
	for _, url := range []string{"https://api.open-meteo.com:8443/v1/forecast", "https://example.invalid/"} {
		var refusal errWeatherGuard
		if _, err := get(syntheticTransport, url); !errors.As(err, &refusal) {
			t.Fatalf("%s: %v, want a guard refusal", url, err)
		}
	}
	stockTransport := newWeatherTransport(noderoots.Pool(), guard.dial)
	stock := &weatherRoundTripper{transport: stockTransport, guard: guard}
	var unknown x509.UnknownAuthorityError
	if _, err := get(stock, "https://api.open-meteo.com/v1/forecast"); !errors.As(err, &unknown) {
		t.Fatalf("Node roots against the synthetic CA: %v, want x509.UnknownAuthorityError", err)
	}
	syntheticTransport.CloseIdleConnections()
	stockTransport.CloseIdleConnections()
	guard.close()
	mu.Lock()
	defer mu.Unlock()
	wantPaths := []string{
		"api.open-meteo.com/v1/forecast?latitude=46.5&longitude=7.5&forecast_hours=1 HTTP/1.1",
		"data.geo.admin.ch/ch.meteoschweiz.ogd-smn/ogd-smn_meta_stations.csv HTTP/1.1",
		"api.open-meteo.com/redirect HTTP/1.1",
	}
	if strings.Join(paths, "\n") != strings.Join(wantPaths, "\n") {
		t.Fatalf("server saw\n%s\nwant\n%s", strings.Join(paths, "\n"), strings.Join(wantPaths, "\n"))
	}
	for _, name := range names {
		if name != "api.open-meteo.com" && name != "data.geo.admin.ch" {
			t.Fatalf("server name %q", name)
		}
	}
	if len(names) < 3 {
		t.Fatalf("TLS handshakes %v", names)
	}
	got := checkWeatherGuardLog(t, readWeatherGuardLog(t, root))
	if got.Refused != 5 || got.Mapped != got.Connected || got.Failed != 0 || got.Mapped < 3 {
		t.Fatalf("counts %+v", got)
	}
	if lookups.Load() != 0 {
		t.Fatalf("%d name lookups", lookups.Load())
	}
}
