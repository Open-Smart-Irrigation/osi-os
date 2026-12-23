package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"sync"
	"testing"
	"time"
)

// weatherGet's timers, headers and connection reuse, and the write gate
// during a fetch. Every request goes through the dial guard to a synthetic
// TLS server on loopback, over newWeatherTransport unchanged.

// weatherGetRig is one server with its guard and transport.
type weatherGetRig struct {
	t         *testing.T
	root      string
	guard     *weatherDialGuard
	transport *http.Transport
	rt        *weatherRoundTripper
	release   chan struct{} // closed at the end: frees held handlers, dials and handshakes

	mu       sync.Mutex
	requests []weatherSeenRequest
}

type weatherSeenRequest struct {
	path, remote string
	header       http.Header
}

// weatherGetDelays hold a new connection: connect before the guard's dial,
// handshake before the server answers the client's hello. A negative delay
// holds it until the test ends.
type weatherGetDelays struct{ connect, handshake time.Duration }

func newWeatherGetRig(t *testing.T, delays weatherGetDelays, handler func(*weatherGetRig, http.ResponseWriter, *http.Request)) *weatherGetRig {
	t.Helper()
	pool, leaf := weatherTestCA(t)
	r := &weatherGetRig{t: t, root: t.TempDir(), release: make(chan struct{})}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.mu.Lock()
		r.requests = append(r.requests, weatherSeenRequest{path: req.URL.Path, remote: req.RemoteAddr, header: req.Header.Clone()})
		r.mu.Unlock()
		handler(r, w, req)
	}))
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	server.TLS = &tls.Config{Certificates: []tls.Certificate{leaf}, GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
		return nil, r.hold(context.Background(), delays.handshake)
	}}
	server.StartTLS()
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(r.release) })
	r.guard = installWeatherGuard("go test binary", r.root, strings.TrimPrefix(server.URL, "https://"), time.Now)
	r.transport = newWeatherTransport(pool, func(ctx context.Context, network, address string) (net.Conn, error) {
		if err := r.hold(ctx, delays.connect); err != nil {
			return nil, err
		}
		return r.guard.dial(ctx, network, address)
	})
	r.rt = &weatherRoundTripper{transport: r.transport, guard: r.guard}
	return r
}

func (r *weatherGetRig) hold(ctx context.Context, d time.Duration) error {
	if d == 0 {
		return nil
	}
	var after <-chan time.Time
	if d > 0 {
		after = time.After(d)
	}
	select {
	case <-after:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-r.release:
		return errors.New("weather get rig: released")
	}
}

// silent keeps a request open without a byte of response.
func (r *weatherGetRig) silent(req *http.Request) {
	select {
	case <-req.Context().Done():
	case <-r.release:
	}
}

func (r *weatherGetRig) get(path string, idle, deadline time.Duration) (string, string, time.Duration, error) {
	url := "https://api.open-meteo.com" + path
	started := time.Now()
	body, err := weatherGet(context.Background(), r.rt, url, idle, deadline)
	return url, string(body), time.Since(started), err
}

func (r *weatherGetRig) seen() []weatherSeenRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]weatherSeenRequest(nil), r.requests...)
}

// finish checks the guard's log: dials connections, all mapped to the
// loopback server and connected, and nothing refused.
func (r *weatherGetRig) finish(dials uint64) {
	r.t.Helper()
	r.transport.CloseIdleConnections()
	r.guard.close()
	want := weatherGuardCounts{Attempts: dials, Mapped: dials, Connected: dials}
	if counts := checkWeatherGuardLog(r.t, readWeatherGuardLog(r.t, r.root)); counts != want {
		r.t.Fatalf("guard totals %+v, want %+v", counts, want)
	}
}

// A connect or a TLS handshake that takes longer than the idle time does not
// trip it: only the deadline bounds the time before there is a connection.
func TestWeatherGetIdleTimerWaitsForConnection(t *testing.T) {
	lookups := weatherResolverBelt(t)
	const idle, slow = time.Second, 2500 * time.Millisecond
	for _, c := range []struct {
		name     string
		delays   weatherGetDelays
		deadline time.Duration
		want     string // "" for success
		dials    uint64
	}{
		{"slow connect", weatherGetDelays{connect: slow}, 60 * time.Second, "", 1},
		{"slow handshake", weatherGetDelays{handshake: slow}, 60 * time.Second, "", 1},
		{"connect past the deadline", weatherGetDelays{connect: -1}, slow, "deadline after 2500 ms: %s", 0},
		{"handshake past the deadline", weatherGetDelays{handshake: -1}, slow, "deadline after 2500 ms: %s", 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newWeatherGetRig(t, c.delays, func(_ *weatherGetRig, w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "fine") })
			url, body, elapsed, err := r.get("/ok", idle, c.deadline)
			if elapsed < slow {
				t.Fatalf("returned after %v, before the %v delay: %q %v", elapsed, slow, body, err)
			}
			if c.want == "" {
				if err != nil || body != "fine" {
					t.Fatalf("%q %v after %v, want success", body, err, elapsed)
				}
			} else if want := fmt.Sprintf(c.want, url); err == nil || err.Error() != want {
				t.Fatalf("error %v, want %q", err, want)
			}
			t.Logf("%v after %v", err, elapsed.Round(time.Millisecond))
			r.finish(c.dials)
		})
	}
	if lookups.Load() != 0 {
		t.Fatalf("%d name lookups", lookups.Load())
	}
}

// Silence after the request gives the module's timeout text, measured from
// the request and not from the start, on a new and on a reused connection.
func TestWeatherGetIdleAfterRequest(t *testing.T) {
	lookups := weatherResolverBelt(t)
	const idle, connect = 500 * time.Millisecond, 1200 * time.Millisecond
	handler := func(r *weatherGetRig, w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/silent" {
			r.silent(req)
			return
		}
		io.WriteString(w, "fine")
	}
	timedOut := func(t *testing.T, r *weatherGetRig, atLeast time.Duration) {
		t.Helper()
		url, _, elapsed, err := r.get("/silent", idle, 60*time.Second)
		if want := "timeout after 500 ms: " + url; err == nil || err.Error() != want {
			t.Fatalf("error %v, want %q", err, want)
		}
		if elapsed < atLeast {
			t.Fatalf("timed out after %v, want at least %v", elapsed, atLeast)
		}
		t.Logf("%v after %v", err, elapsed.Round(time.Millisecond))
	}
	t.Run("new connection", func(t *testing.T) {
		r := newWeatherGetRig(t, weatherGetDelays{connect: connect}, handler)
		timedOut(t, r, connect+idle)
		if seen := r.seen(); len(seen) != 1 || seen[0].path != "/silent" {
			t.Fatalf("server saw %+v, want the silent request", seen)
		}
		r.finish(1)
	})
	t.Run("reused connection", func(t *testing.T) {
		r := newWeatherGetRig(t, weatherGetDelays{}, handler)
		if _, body, _, err := r.get("/ok", 15*time.Second, 60*time.Second); err != nil || body != "fine" {
			t.Fatalf("first request: %q %v", body, err)
		}
		timedOut(t, r, idle)
		seen := r.seen()
		if len(seen) != 2 || seen[1].path != "/silent" || seen[0].remote != seen[1].remote {
			t.Fatalf("server saw %+v, want both requests on one connection", seen)
		}
		r.finish(1)
	})
	if lookups.Load() != 0 {
		t.Fatalf("%d name lookups", lookups.Load())
	}
}

// A kept-alive connection that the server drops under the next GET: the
// transport repeats the GET on a new connection by itself, and that dial may
// take longer than the idle time. The trace pins the order of the calls that
// move the idle timer: the first attempt's WroteRequest comes before the
// retry's GetConn, so it cannot start the timer during the second dial.
func TestWeatherGetStaleConnectionRetry(t *testing.T) {
	lookups := weatherResolverBelt(t)
	const idle, slow = time.Second, 2500 * time.Millisecond
	r := newWeatherGetRig(t, weatherGetDelays{}, func(r *weatherGetRig, w http.ResponseWriter, _ *http.Request) {
		if len(r.seen()) != 2 {
			io.WriteString(w, "fine")
			return
		}
		// The second request has arrived: close without a byte of response.
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Errorf("hijack: %v", err)
			return
		}
		conn.Close()
	})
	var mu sync.Mutex
	var events []string
	note := func(event string) {
		mu.Lock()
		defer mu.Unlock()
		events = append(events, event)
	}
	dials, dial := 0, r.transport.DialContext
	r.transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		mu.Lock()
		dials++
		n := dials
		mu.Unlock()
		note(fmt.Sprintf("dial %d", n))
		if n == 2 {
			if err := r.hold(ctx, slow); err != nil {
				return nil, err
			}
		}
		return dial(ctx, network, address)
	}
	// weatherGet adds its own trace to this one; both see every call.
	ctx := httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{
		GetConn:              func(address string) { note("get " + address) },
		GotConn:              func(info httptrace.GotConnInfo) { note(fmt.Sprintf("got reused=%v", info.Reused)) },
		WroteRequest:         func(info httptrace.WroteRequestInfo) { note(fmt.Sprintf("wrote %v", info.Err)) },
		GotFirstResponseByte: func() { note("response") },
	})
	if body, err := weatherGet(ctx, r.rt, "https://api.open-meteo.com/first", idle, 60*time.Second); err != nil || string(body) != "fine" {
		t.Fatalf("first request: %q %v", body, err)
	}
	started := time.Now()
	body, err := weatherGet(ctx, r.rt, "https://api.open-meteo.com/stale", idle, 60*time.Second)
	elapsed := time.Since(started)
	if err != nil || string(body) != "fine" {
		t.Fatalf("stale connection: %q %v after %v, want success on the retry", body, err, elapsed)
	}
	if elapsed < slow {
		t.Fatalf("returned after %v, before the %v dial", elapsed, slow)
	}
	mu.Lock()
	got := strings.Join(events, "\n")
	mu.Unlock()
	want := strings.Join([]string{
		"get api.open-meteo.com:443", "dial 1", "got reused=false", "wrote <nil>", "response",
		"get api.open-meteo.com:443", "got reused=true", "wrote <nil>",
		"get api.open-meteo.com:443", "dial 2", "got reused=false", "wrote <nil>", "response",
	}, "\n")
	if got != want {
		t.Fatalf("trace\n%s\nwant\n%s", got, want)
	}
	seen := r.seen()
	if len(seen) != 3 || seen[0].path != "/first" || seen[1].path != "/stale" || seen[2].path != "/stale" ||
		seen[0].remote != seen[1].remote || seen[1].remote == seen[2].remote {
		t.Fatalf("server saw %+v, want /first and /stale on one connection, then /stale on another", seen)
	}
	r.finish(2)
	if lookups.Load() != 0 {
		t.Fatalf("%d name lookups", lookups.Load())
	}
}

// As in Node, no Accept-Encoding is sent and a body is not decompressed: a
// broken gzip body keeps its status text, and with a 200 its bytes.
func TestWeatherGetNoCompression(t *testing.T) {
	lookups := weatherResolverBelt(t)
	const corrupted = "\x1f\x8b\x08 not a gzip stream"
	r := newWeatherGetRig(t, weatherGetDelays{}, func(_ *weatherGetRig, w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Encoding", "gzip")
		if req.URL.Path == "/busy" {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
		io.WriteString(w, corrupted)
	})
	url, _, _, err := r.get("/busy", 15*time.Second, 60*time.Second)
	if want := "HTTP 503 from " + url; err == nil || err.Error() != want {
		t.Fatalf("corrupted gzip with 503: %v, want %q", err, want)
	}
	if _, body, _, err := r.get("/ok", 15*time.Second, 60*time.Second); err != nil || body != corrupted {
		t.Fatalf("corrupted gzip with 200: %q %v, want the bytes as sent", body, err)
	}
	seen := r.seen()
	if len(seen) != 2 {
		t.Fatalf("server saw %+v, want 2 requests", seen)
	}
	for _, request := range seen {
		if values, sent := request.header["Accept-Encoding"]; sent {
			t.Fatalf("%s sent Accept-Encoding %q", request.path, values)
		}
		if got := request.header.Get("User-Agent"); got != "osi-os weather-provider" {
			t.Fatalf("%s sent User-Agent %q", request.path, got)
		}
	}
	r.finish(1)
	if lookups.Load() != 0 {
		t.Fatalf("%d name lookups", lookups.Load())
	}
}

// While a fetch is blocked, a writer gets the exclusive gate and commits.
// The response waits for that write, for one request to each provider.
func TestWeatherProviderTickWriteGateFreeDuringFetch(t *testing.T) {
	lookups := weatherResolverBelt(t)
	db := weatherTestDB(t, t.TempDir(), []string{weatherTestUser,
		"CREATE TABLE weather_gate_probe(host TEXT)",
		"INSERT INTO irrigation_zones(id,name,user_id,latitude,longitude,weather_source) VALUES(1,'zone 1',1,46.0,8.0,'open_meteo')",
		"INSERT INTO irrigation_zones(id,name,user_id,latitude,longitude,weather_source) VALUES(2,'zone 2',1,46.95,7.45,'meteoswiss')"})
	defer db.Close()
	b := &backend{db: db}
	r := newWeatherGetRig(t, weatherGetDelays{}, func(_ *weatherGetRig, w http.ResponseWriter, req *http.Request) {
		wrote := make(chan error, 1)
		go func() {
			b.writes.Lock()
			defer b.writes.Unlock()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, err := db.ExecContext(ctx, "INSERT INTO weather_gate_probe(host) VALUES(?)", req.Host)
			wrote <- err
		}()
		select {
		case err := <-wrote:
			if err != nil {
				t.Errorf("write during the request to %s: %v", req.Host, err)
			}
		case <-time.After(10 * time.Second):
			t.Errorf("no writer could run during the request to %s", req.Host)
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	b.weatherHTTP, b.weatherGuard = r.rt, r.guard
	done := make(chan error, 1)
	go func() { done <- b.tick(t.Context(), "weather-provider-tick") }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(45 * time.Second):
		t.Fatal("the weather tick did not return")
	}
	rows, err := queryValues(context.Background(), db, "SELECT (SELECT group_concat(host, ' ') FROM (SELECT host FROM weather_gate_probe ORDER BY rowid)) AS hosts, "+
		"(SELECT COUNT(*) FROM weather_locations WHERE last_error LIKE 'HTTP 503 from https://%') AS failed")
	if err != nil || len(rows) != 1 {
		t.Fatalf("%v %v", rows, err)
	}
	if got, want := weatherStringify(t, rows[0]), `{"hosts":"api.open-meteo.com data.geo.admin.ch","failed":2}`; got != want {
		t.Fatalf("after the tick: %s, want %s", got, want)
	}
	r.finish(2)
	if lookups.Load() != 0 {
		t.Fatalf("%d name lookups", lookups.Load())
	}
}
