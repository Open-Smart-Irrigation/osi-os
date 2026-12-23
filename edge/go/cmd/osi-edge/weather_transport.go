package main

// The transport of weather-provider-tick (osi-weather-provider httpDeps at
// f7466016: Node https with its bundled roots, no proxy, redirects never
// followed), and the dial guard that keeps every process that is not a
// device off the two providers.
//
// The choice is made once, when runActive builds the backend, before any
// timer starts. A device (no test binary, no test hooks, no alternate data
// root) gets the stock dialer. Anything else gets weatherDialGuard: it maps
// the two pinned origins to one literal loopback address before any name
// is resolved, refuses every other address before dialling, and writes a
// line for its installation, for each attempt and at exit. There is no
// fallback to the stock dialer: a guard that cannot install refuses every
// dial.
//
// The forecast transport (forecast_transport.go) shares this choice, this
// guard and its log, with its own origins.
//
// Both paths refuse a request whose URL is not exactly one of the two https
// origins before the transport sees it: the dialer gets host:port only, so
// http://api.open-meteo.com:443 would otherwise pass as the pinned origin.

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"osi-edge/internal/noderoots"
)

// weatherOrigins are the host:port pairs the transport dials for the two
// base URLs (index.js:99 and :175 at f7466016), both https on port 443.
var weatherOrigins = map[string]bool{
	"api.open-meteo.com:443": true,
	"data.geo.admin.ch:443":  true,
}

// weatherRequestHosts are the hosts of the two base URLs, which carry no
// port and no user information.
var weatherRequestHosts = map[string]bool{
	"api.open-meteo.com": true,
	"data.geo.admin.ch":  true,
}

// weatherGuardLogName is the guard's log under the alternate data root.
const weatherGuardLogName = "weather-guard.jsonl"

// newWeatherTransport is httpDeps' client: TLS verified against roots with
// the request's host as the server name, HTTP/1.1, no proxy. As in Node, no
// Accept-Encoding is sent and a body is never decompressed, so a broken
// compressed body cannot hide the response status. dial opens the TCP
// connection only. Callers use RoundTrip, which never follows a redirect.
func newWeatherTransport(roots *x509.CertPool, dial func(context.Context, string, string) (net.Conn, error)) *http.Transport {
	return &http.Transport{
		Proxy:               nil,
		DialContext:         dial,
		TLSClientConfig:     &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout: weatherDeadline,
		ForceAttemptHTTP2:   false,
		DisableCompression:  true,
		MaxIdleConns:        4,
		IdleConnTimeout:     90 * time.Second,
	}
}

// weatherGuardReason says why this process must not reach the providers,
// in the order of the reboot rule; "" on a device.
func weatherGuardReason(testHooks, inTest bool, root string) string {
	switch {
	case inTest:
		return "go test binary"
	case testHooks:
		return "test hooks"
	case root != "":
		return "alternate data root"
	}
	return ""
}

// newWeatherHTTP is the one construction runActive makes. readTarget reads
// OSI_EDGE_TEST_WEATHER_ADDR, the test-only loopback address the guard maps
// both origins to. It is called only under test hooks or an alternate data
// root: the stock path never reads it, and a test binary without either
// signal gets a guard with no target, which refuses every dial. The guard
// is nil on a device.
func newWeatherHTTP(testHooks, inTest bool, root string, readTarget func() string) (*weatherRoundTripper, *weatherDialGuard) {
	reason := weatherGuardReason(testHooks, inTest, root)
	if reason == "" {
		var dialer net.Dialer
		return &weatherRoundTripper{transport: newWeatherTransport(noderoots.Pool(), dialer.DialContext)}, nil
	}
	target := ""
	if testHooks || root != "" {
		target = readTarget()
	}
	guard := installWeatherGuard(reason, root, target, time.Now)
	return &weatherRoundTripper{transport: newWeatherTransport(noderoots.Pool(), guard.dial), guard: guard}, guard
}

// weatherRoundTripper is the weather requests' RoundTripper: the exact
// origin check, then the transport.
type weatherRoundTripper struct {
	transport *http.Transport
	guard     *weatherDialGuard
}

// weatherRequestOrigin is true only for https://api.open-meteo.com and
// https://data.geo.admin.ch, with no port, user information or other Host.
func weatherRequestOrigin(req *http.Request) bool {
	u := req.URL
	return u != nil && u.Scheme == "https" && u.User == nil && u.Opaque == "" &&
		weatherRequestHosts[u.Host] && (req.Host == "" || req.Host == u.Host)
}

// requestOrigin names a refused request without its path, query or user.
func requestOrigin(req *http.Request) string {
	if req.URL == nil {
		return "(no URL)"
	}
	return (&url.URL{Scheme: req.URL.Scheme, Host: req.URL.Host}).String()
}

func (w *weatherRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if !weatherRequestOrigin(req) {
		reason := "not a pinned https origin: " + requestOrigin(req)
		w.guard.refuseRequest(reason)
		if req.Body != nil {
			req.Body.Close()
		}
		return nil, errors.New("weather request refused: " + reason)
	}
	return w.transport.RoundTrip(req)
}

// errWeatherGuard is every refusal of the guard.
type errWeatherGuard struct{ reason string }

func (e errWeatherGuard) Error() string { return "weather dial guard: " + e.reason }

// weatherGuardCounts are the totals the install and exit lines carry.
type weatherGuardCounts struct {
	Attempts  uint64 `json:"attempts"`
	Mapped    uint64 `json:"mapped"`
	Refused   uint64 `json:"refused"`
	Connected uint64 `json:"connected"`
	Failed    uint64 `json:"failed"`
}

// weatherDialGuard is the recording dialer. refusal, when set at install,
// refuses every attempt: no target, an invalid target, or no log.
type weatherDialGuard struct {
	mu      sync.Mutex
	reason  string
	target  string
	refusal string
	file    *os.File
	now     func() time.Time
	seq     uint64
	counts  weatherGuardCounts
	closed  bool
}

func installWeatherGuard(reason, root, target string, now func() time.Time) *weatherDialGuard {
	g := &weatherDialGuard{reason: reason, now: now}
	if file, err := weatherGuardLog(root); err != nil {
		g.refusal = err.Error()
	} else {
		g.file = file
	}
	if g.refusal == "" {
		if t, err := weatherGuardTarget(target); err != nil {
			g.refusal = err.Error()
		} else {
			g.target = t
		}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.write(map[string]any{"event": "install", "backend": "go", "reason": reason,
		"target": nullable(g.target), "refusal": nullable(g.refusal), "counts": g.counts})
	return g
}

// weatherGuardLog opens the guard's log under an absolute alternate root;
// without one there is no log and every dial is refused.
func weatherGuardLog(root string) (*os.File, error) {
	if root == "" {
		return nil, errors.New("no alternate data root for the guard log")
	}
	if !filepath.IsAbs(root) {
		return nil, errors.New("alternate data root is not absolute: " + root)
	}
	real, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil, errors.New("alternate data root: " + err.Error())
	}
	if real == "/" || real == "/data" || strings.HasPrefix(real, "/data/") {
		return nil, errors.New("alternate data root resolves to " + real)
	}
	file, err := os.OpenFile(filepath.Join(real, weatherGuardLogName), os.O_WRONLY|os.O_APPEND|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, errors.New("guard log: " + err.Error())
	}
	return file, nil
}

// weatherGuardTarget accepts exactly 127.0.0.1:port or [::1]:port, port
// 1-65535 in canonical form: no other loopback address, alias, mapped or
// expanded form, or name.
func weatherGuardTarget(target string) (string, error) {
	if target == "" {
		return "", errors.New("no loopback target")
	}
	port, ok := strings.CutPrefix(target, "127.0.0.1:")
	if !ok {
		port, ok = strings.CutPrefix(target, "[::1]:")
	}
	n, err := strconv.Atoi(port)
	if !ok || err != nil || n < 1 || n > 65535 || strconv.Itoa(n) != port {
		return "", errors.New("invalid loopback target: " + target)
	}
	return target, nil
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// write appends one line with the time and the process id; the caller
// holds mu. A line that cannot be written closes the guard to further
// dials.
func (g *weatherDialGuard) write(line map[string]any) {
	line["t"] = g.now().UnixMilli()
	line["pid"] = os.Getpid()
	data, err := json.Marshal(line)
	if err == nil && g.file != nil {
		_, err = g.file.Write(append(data, '\n'))
	}
	if g.file == nil || err != nil {
		if err != nil && g.refusal == "" {
			g.refusal = "guard log write: " + err.Error()
		}
		log.Printf("weather dial guard: %s", data)
	}
}

// dial is the weather transport's DialContext: only a pinned origin passes.
func (g *weatherDialGuard) dial(ctx context.Context, network, address string) (net.Conn, error) {
	unlisted := ""
	if !weatherOrigins[address] {
		unlisted = "not a pinned weather origin: " + address
	}
	return g.dialTarget(ctx, network, address, unlisted)
}

// dialTarget is the dial of both transports. The attempt line is written
// before any dial; an address with an unlisted reason is refused, and any
// other is dialled only with a target and only at that literal loopback
// target, so no name is ever resolved.
func (g *weatherDialGuard) dialTarget(ctx context.Context, network, address, unlisted string) (net.Conn, error) {
	g.mu.Lock()
	g.seq++
	seq := g.seq
	g.counts.Attempts++
	refusal := g.refusal
	switch {
	case g.closed:
		refusal = "guard closed"
	case network != "tcp" && network != "tcp4" && network != "tcp6":
		refusal = "network " + network
	case unlisted != "":
		refusal = unlisted
	}
	line := map[string]any{"event": "attempt", "seq": seq, "network": network, "address": address}
	if refusal != "" {
		g.counts.Refused++
		line["outcome"], line["reason"] = "refused", refusal
	} else {
		g.counts.Mapped++
		line["outcome"], line["to"] = "mapped", g.target
	}
	g.write(line)
	if refusal == "" && g.refusal != "" {
		// The attempt line could not be written: count it refused.
		refusal = g.refusal
		g.counts.Mapped--
		g.counts.Refused++
	}
	target := g.target
	g.mu.Unlock()
	if refusal != "" {
		return nil, &net.OpError{Op: "dial", Net: network, Err: errWeatherGuard{refusal}}
	}
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "tcp", target)
	g.mu.Lock()
	defer g.mu.Unlock()
	result := map[string]any{"event": "result", "seq": seq, "ok": err == nil}
	if err != nil {
		g.counts.Failed++
		result["error"] = err.Error()
	} else {
		g.counts.Connected++
	}
	g.write(result)
	return conn, err
}

// refuseRequest records a request refused before the transport, as a
// refused attempt; nothing without a guard.
func (g *weatherDialGuard) refuseRequest(reason string) {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.seq++
	g.counts.Attempts++
	g.counts.Refused++
	g.write(map[string]any{"event": "attempt", "seq": g.seq, "network": "request", "outcome": "refused", "reason": reason})
}

// close writes the exit line with the totals and refuses later dials.
func (g *weatherDialGuard) close() {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return
	}
	g.closed = true
	g.write(map[string]any{"event": "exit", "backend": "go", "counts": g.counts})
	if g.file != nil {
		if err := g.file.Close(); err != nil {
			log.Printf("weather dial guard: close log: %v", err)
		}
	}
}

// snapshot returns the totals, for tests.
func (g *weatherDialGuard) snapshot() weatherGuardCounts {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.counts
}
