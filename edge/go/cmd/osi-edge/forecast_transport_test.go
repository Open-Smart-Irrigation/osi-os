package main

// The forecast transport behind the shared dial guard, and the limits of its
// client. Every connection here ends at a synthetic server on loopback; the
// resolver belt counts name lookups, which must stay 0.

import (
	"compress/gzip"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"osi-edge/internal/jsvalue"
	"osi-edge/internal/noderoots"
)

const forecastTestAgri = "https://openagri.test"

// The device construction, and the choice off a device. Nothing external is
// dialled: the stock dialer is only pointed at a loopback listener.
func TestForecastTransportConstruction(t *testing.T) {
	lookups := weatherResolverBelt(t)
	ln, accepted := weatherCountingListener(t)
	stock := newForecastHTTP(false, false, "", nil)
	transport := stock.transport
	if stock.guard != nil || transport.Proxy != nil || !transport.DisableCompression || transport.ForceAttemptHTTP2 || transport.TLSNextProto != nil {
		t.Error("stock transport: want no guard, proxy, compression or HTTP/2")
	}
	if transport.IdleConnTimeout != 5*time.Second {
		t.Errorf("idle connections kept %v, want Node's 5 s", transport.IdleConnTimeout)
	}
	config := transport.TLSClientConfig
	if config == nil || config.RootCAs == nil || !config.RootCAs.Equal(noderoots.Pool()) || config.ServerName != "" ||
		config.InsecureSkipVerify || config.VerifyPeerCertificate != nil || config.VerifyConnection != nil {
		t.Error("stock transport does not verify the request's host against the Node roots")
	}
	conn, err := transport.DialContext(t.Context(), "tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("stock dial: %v", err)
	}
	conn.Close()

	// Every signal of weatherGuardReason, without a guard: refused, never the
	// stock dialer.
	for name, rt := range map[string]*forecastRoundTripper{
		"test binary": newForecastHTTP(false, true, "", nil),
		"test hooks":  newForecastHTTP(true, false, "", nil),
		"data root":   newForecastHTTP(false, false, t.TempDir(), nil),
	} {
		var refusal errWeatherGuard
		if _, err := rt.RoundTrip(forecastTestGet(t, "https://api.open-meteo.com/v1/forecast")); !errors.As(err, &refusal) {
			t.Errorf("%s: %v, want a guard refusal", name, err)
		}
		if _, err := rt.transport.DialContext(t.Context(), "tcp", ln.Addr().String()); !errors.As(err, &refusal) {
			t.Errorf("%s: direct dial %v, want a guard refusal", name, err)
		}
	}
	// A guard always wins, whatever the signals say.
	guard := installWeatherGuard("test hooks", t.TempDir(), "", weatherTestClock())
	defer guard.close()
	if _, err := newForecastHTTP(false, false, "", guard).RoundTrip(forecastTestGet(t, "https://api.open-meteo.com/v1/forecast")); err == nil ||
		!strings.Contains(err.Error(), "no loopback target") {
		t.Errorf("guard without a target: %v", err)
	}
	time.Sleep(20 * time.Millisecond)
	if accepted() != 1 || lookups.Load() != 0 {
		t.Fatalf("accepted %d, lookups %d; want 1 and 0", accepted(), lookups.Load())
	}
}

func forecastTestGet(t *testing.T, target string) *http.Request {
	t.Helper()
	request, err := http.NewRequest(http.MethodGet, target, nil)
	if err != nil {
		t.Fatal(err)
	}
	return request
}

// Only the four paths pass, with the scheme each one had in 0.9.
func TestForecastRequestOrigins(t *testing.T) {
	const bundle = "/api/v1/sync/gateways/0016C001F1000001/environment-bundles?zoneUuid=z"
	for _, c := range []struct {
		target, base, fallback string
		allowed                bool
	}{
		{target: "https://api.open-meteo.com/v1/forecast?x=1", allowed: true},
		{target: "https://archive-api.open-meteo.com/v1/archive", allowed: true},
		{target: "http://api.open-meteo.com/v1/forecast"},
		{target: "http://api.open-meteo.com:443/v1/forecast"},
		{target: "https://api.open-meteo.com:8443/v1/forecast"},
		{target: "https://user@api.open-meteo.com/v1/forecast"},
		{target: "https://data.geo.admin.ch/x.csv"},
		{target: "https://example.invalid/"},
		{target: "http://openagri.test:8080/api/data/weather/", base: " http://openagri.test:8080/ ", allowed: true},
		{target: "https://openagri.test/api/data/weather/", fallback: "https://openagri.test", allowed: true},
		{target: "https://openagri.test/api/data/weather/"},
		{target: "http://openagri.test/api/data/weather/", base: "https://openagri.test"},
		{target: "https://openagri.test:444/api/data/weather/", base: "https://openagri.test"},
		{target: "https://cloud.invalid" + bundle, allowed: true},
		{target: "https://cloud.invalid/osi" + bundle, allowed: true},
		{target: "http://127.0.0.1:8080" + bundle, allowed: true},
		{target: "http://cloud.invalid" + bundle},
		{target: "http://127.0.0.1@cloud.invalid" + bundle},
		{target: "https://cloud.invalid/api/v1/sync/edge/events"},
		{target: "https://cloud.invalid/x?y=/api/v1/sync/gateways/a/environment-bundles"},
	} {
		t.Setenv("OPENAGRI_WEATHER_URL", c.base)
		t.Setenv("OPENAGRI_WEATHER_BASE_URL", c.fallback)
		if got := forecastRequestOrigin(forecastTestGet(t, c.target)); got != c.allowed {
			t.Errorf("%s (base %q, fallback %q): allowed %v, want %v", c.target, c.base, c.fallback, got, c.allowed)
		}
	}
	host := forecastTestGet(t, "https://api.open-meteo.com/v1/forecast")
	host.Host = "example.invalid"
	post, _ := http.NewRequest(http.MethodPost, "https://cloud.invalid"+bundle, nil)
	if forecastRequestOrigin(host) || forecastRequestOrigin(post) {
		t.Error("another Host header or a POST to the bundle passed")
	}

	// A refusal closes the body, reaches no dialer and names no path or user.
	guard := installWeatherGuard("test hooks", t.TempDir(), "", weatherTestClock())
	defer guard.close()
	closed := false
	refused, _ := http.NewRequest(http.MethodPost, "https://user:secret@example.invalid/path", weatherClosingBody{&closed})
	_, err := newForecastHTTP(true, true, "", guard).RoundTrip(refused)
	if err == nil || err.Error() != "forecast request refused: not a forecast origin: https://example.invalid" || !closed {
		t.Errorf("refusal %v, body closed %v", err, closed)
	}
	if got := guard.snapshot(); got != (weatherGuardCounts{Attempts: 1, Refused: 1}) {
		t.Errorf("counts %+v", got)
	}
}

// The guard's dial takes only the address RoundTrip approved for the request.
func TestForecastGuardDialsOnlyApprovedAddress(t *testing.T) {
	lookups := weatherResolverBelt(t)
	ln, _ := weatherCountingListener(t)
	root := t.TempDir()
	guard := installWeatherGuard("test hooks", root, ln.Addr().String(), weatherTestClock())
	approved := context.WithValue(t.Context(), forecastAddressKey{}, "cloud.invalid:443")
	conn, err := guard.dialForecast(approved, "tcp", "cloud.invalid:443")
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
	for _, c := range []struct {
		ctx              context.Context
		network, address string
	}{
		{t.Context(), "tcp", "api.open-meteo.com:443"},
		{t.Context(), "tcp", ln.Addr().String()},
		{approved, "tcp", "other.invalid:443"},
		{approved, "udp", "cloud.invalid:443"},
	} {
		var refusal errWeatherGuard
		if conn, err := guard.dialForecast(c.ctx, c.network, c.address); conn != nil || !errors.As(err, &refusal) {
			t.Errorf("%s %s: %v %v, want a refusal", c.network, c.address, conn, err)
		}
	}
	// The weather transport's own list is unchanged.
	if _, err := guard.dial(approved, "tcp", "cloud.invalid:443"); err == nil {
		t.Error("the weather dial took a forecast address")
	}
	guard.close()
	if got := checkWeatherGuardLog(t, readWeatherGuardLog(t, root)); got != (weatherGuardCounts{Attempts: 6, Mapped: 1, Refused: 5, Connected: 1}) {
		t.Errorf("counts %+v", got)
	}
	if lookups.Load() != 0 {
		t.Errorf("%d name lookups", lookups.Load())
	}
}

type forecastTestSeen struct{ line, authorization string }

// forecastRig is a TLS server for all four paths behind an installed guard.
type forecastRig struct {
	b     *backend
	guard *weatherDialGuard
	root  string
	pool  *x509.CertPool
	mu    sync.Mutex
	seen  []forecastTestSeen
}

// newForecastRig links zone 1 to https://cloud.invalid, gives it coordinates
// and configures OpenAgri with a login. The transport trusts the synthetic CA.
func newForecastRig(t *testing.T, names []string, handler func(http.ResponseWriter, *http.Request)) *forecastRig {
	t.Helper()
	pool, leaf := weatherTestCA(t, names...)
	r := &forecastRig{root: t.TempDir(), pool: pool}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.ProtoMajor != 1 || req.Header.Get("Accept-Encoding") != "" || len(req.Header["User-Agent"]) != 0 {
			t.Errorf("%s %s: headers 0.9 does not send: %v", req.Host, req.Proto, req.Header)
		}
		r.mu.Lock()
		r.seen = append(r.seen, forecastTestSeen{req.Method + " " + req.Host + req.URL.Path, req.Header.Get("Authorization")})
		r.mu.Unlock()
		handler(w, req)
	}))
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	server.TLS = &tls.Config{Certificates: []tls.Certificate{leaf}}
	server.StartTLS()
	t.Cleanup(server.Close)

	r.b, _ = zoneSharedTestBackend(t, "https://cloud.invalid", 0, "")
	zoneEnvTestExec(t, r.b, `UPDATE irrigation_zones SET latitude=46.5, longitude=7 WHERE id=1`)
	for name, value := range map[string]string{"URL": forecastTestAgri, "BASE_URL": "", "BEARER_TOKEN": "", "USERNAME": "synthetic-user",
		"PASSWORD": "synthetic-password", "RADIUS_KM": "", "FORECAST_CACHE_MINUTES": "", "CURRENT_CACHE_MINUTES": ""} {
		t.Setenv("OPENAGRI_WEATHER_"+name, value)
	}
	r.guard = installWeatherGuard("go test binary", r.root, strings.TrimPrefix(server.URL, "https://"), time.Now)
	r.b.forecastHTTP = &forecastRoundTripper{transport: newWeatherTransport(pool, r.guard.dialForecast), guard: r.guard}
	return r
}

// run takes all four paths through the production callers.
func (r *forecastRig) run(t *testing.T) (summary jsvalue.Value, weather *daFetched, warnings []string) {
	t.Helper()
	summary = zoneEnvTestSummary(t, r.b)
	weather = r.b.daProviderWeather(t.Context(), "Field", jsvalue.Num(46.5), jsvalue.Num(7), "UTC", "2026-06-14",
		func(text string) { warnings = append(warnings, text) })
	return summary, weather, warnings
}

func (r *forecastRig) lines() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, seen := range r.seen {
		out = append(out, seen.line)
	}
	return out
}

// checkTokens: each credential reached its own server only.
func (r *forecastRig) checkTokens(t *testing.T) {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, seen := range r.seen {
		want := ""
		switch {
		case strings.Contains(seen.line, " cloud.invalid/"):
			want = "Bearer " + zoneSharedTestToken
		case strings.Contains(seen.line, " openagri.test/api/data/"), strings.Contains(seen.line, " openagri.test/api/v1/history/"):
			want = "Bearer synthetic-jwt"
		}
		if seen.authorization != want {
			t.Errorf("%s: the authorization header is not the one for this server", seen.line)
		}
	}
}

var forecastTestNames = []string{"archive-api.open-meteo.com", "cloud.invalid", "openagri.test"}

const (
	forecastTestLogin  = "POST openagri.test/api/v1/auth/token"
	forecastTestBundle = "GET cloud.invalid/api/v1/sync/gateways/0016C001F1000001/environment-bundles"
)

func TestForecastFourPathsOverGuardedTLS(t *testing.T) {
	lookups := weatherResolverBelt(t)
	r := newForecastRig(t, forecastTestNames, func(w http.ResponseWriter, req *http.Request) {
		answer := zoneForecastTestMeteo()
		switch req.Host + req.URL.Path {
		case "openagri.test/api/v1/auth/token":
			answer = `{"jwt_token":"synthetic-jwt"}`
		case "openagri.test/api/data/weather/":
			answer = zoneCurrentTestAgri
		case "openagri.test/api/data/forecast5/":
			answer = "[]"
		case "openagri.test/api/v1/history/hourly/":
			answer = daWeatherTestNoRain
		case "archive-api.open-meteo.com/v1/archive":
			answer = daWeatherTestArchive
		case "cloud.invalid/api/v1/sync/gateways/0016C001F1000001/environment-bundles":
			answer = zoneSharedTestBundle
		}
		io.WriteString(w, answer)
	})
	summary, weather, warnings := r.run(t)
	zoneEnvTestWant(t, summary, map[string]string{
		"display.mode": `"shared_server"`, "zoneName": `"Fetched"`,
		"online.source": `"openagri"`, "online.cacheStatus": `"live"`,
		"forecast.source": `"open_meteo"`, "forecast.cacheStatus": `"live"`,
	})
	if len(warnings) != 0 || weather == nil || weather.rainSource != "open_meteo" || weather.vpdSource != "openagri" {
		t.Errorf("dendrometer day %+v, warnings %q", weather, warnings)
	}
	want := []string{
		forecastTestLogin, "GET openagri.test/api/data/weather/",
		forecastTestLogin, "GET openagri.test/api/data/forecast5/", "GET api.open-meteo.com/v1/forecast",
		forecastTestBundle,
		forecastTestLogin, "POST openagri.test/api/v1/history/hourly/", "GET archive-api.open-meteo.com/v1/archive",
	}
	if got := r.lines(); !slices.Equal(got, want) {
		t.Errorf("requests %q, want %q", got, want)
	}
	r.checkTokens(t)
	r.guard.close()
	if got := checkWeatherGuardLog(t, readWeatherGuardLog(t, r.root)); got.Refused != 0 || got.Failed != 0 || got.Connected < 4 {
		t.Errorf("counts %+v", got)
	}
	if lookups.Load() != 0 {
		t.Errorf("%d name lookups", lookups.Load())
	}
}

// A redirect is a failure on all four paths: one request each, nothing at the
// new address, and no credential anywhere but at its own server.
func TestForecastRedirectIsNeverFollowed(t *testing.T) {
	lookups := weatherResolverBelt(t)
	output := zoneSharedTestLog(t)
	for _, status := range []int{301, 302, 303, 307, 308} {
		for _, location := range []string{"https://api.open-meteo.com/landed", "/landed", "http://127.0.0.1:1/landed"} {
			r := newForecastRig(t, forecastTestNames, func(w http.ResponseWriter, req *http.Request) {
				w.Header().Set("Location", location)
				w.WriteHeader(status)
			})
			// A static token takes the login out of the way, so that both
			// OpenAgri data requests carry it into the redirect.
			t.Setenv("OPENAGRI_WEATHER_BEARER_TOKEN", "synthetic-jwt")
			summary, weather, warnings := r.run(t)
			zoneEnvTestWant(t, summary, map[string]string{"display.mode": `"local_fallback"`,
				"online.cacheStatus": `"miss"`, "forecast.cacheStatus": `"miss"`})
			failed := fmt.Sprintf("status=%d reason=http_error", status)
			if weather != nil || !slices.Equal(warnings, []string{
				"OpenAgri weather failed zone Field: " + failed, "Weather API failed zone Field: " + failed}) {
				t.Errorf("%d: dendrometer day %+v, warnings %q", status, weather, warnings)
			}
			want := []string{
				"GET openagri.test/api/data/weather/", "GET api.open-meteo.com/v1/forecast",
				"GET openagri.test/api/data/forecast5/", "GET api.open-meteo.com/v1/forecast",
				forecastTestBundle,
				"POST openagri.test/api/v1/history/hourly/", "GET archive-api.open-meteo.com/v1/archive",
			}
			if got := r.lines(); !slices.Equal(got, want) {
				t.Errorf("%d to %s: requests %q, want %q", status, location, got, want)
			}
			r.checkTokens(t)
			r.guard.close()
			for _, line := range readWeatherGuardLog(t, r.root) {
				if strings.Contains(line.Address, "127.0.0.1") || line.Outcome == "refused" {
					t.Errorf("%d to %s: guard line %+v", status, location, line)
				}
			}
		}
	}
	if text := output.String(); strings.Contains(text, "synthetic-") || strings.Contains(text, "landed") {
		t.Errorf("log carries a credential or an address: %q", text)
	}
	if lookups.Load() != 0 {
		t.Errorf("%d name lookups", lookups.Load())
	}
}

// The production construction against a certificate the Node roots do not
// know, and a trusted one for another name: the handshake ends the request, so
// the server sees none and no credential leaves.
func TestForecastRefusesBadCertificate(t *testing.T) {
	lookups := weatherResolverBelt(t)
	bundle := "https://cloud.invalid/api/v1/sync/gateways/0016C001F1000001/environment-bundles?zoneUuid=z"
	unexpected := func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "[]") }

	zoneSharedTestLog(t)
	r := newForecastRig(t, forecastTestNames, unexpected)
	production := newForecastHTTP(false, true, r.root, r.guard)
	r.b.forecastHTTP = production
	summary, weather, _ := r.run(t)
	zoneEnvTestWant(t, summary, map[string]string{"display.mode": `"local_fallback"`,
		"online.cacheStatus": `"miss"`, "forecast.cacheStatus": `"miss"`})
	if weather != nil {
		t.Errorf("dendrometer day %+v", weather)
	}
	for _, target := range []string{bundle, "https://api.open-meteo.com/v1/forecast", "https://archive-api.open-meteo.com/v1/archive", forecastTestAgri + "/"} {
		var unknown x509.UnknownAuthorityError
		if _, err := production.RoundTrip(forecastTestGet(t, target)); !errors.As(err, &unknown) {
			t.Errorf("%s: %v, want x509.UnknownAuthorityError", target, err)
		}
	}
	if got := r.lines(); len(got) != 0 {
		t.Errorf("requests over an unverified connection: %q", got)
	}
	if got := r.guard.snapshot(); got.Refused != 0 || got.Connected == 0 || got.Mapped != got.Connected {
		t.Errorf("counts %+v", got)
	}

	// The CA is trusted here, the names are not in the certificate.
	r = newForecastRig(t, nil, unexpected)
	for _, target := range []string{bundle, "https://archive-api.open-meteo.com/v1/archive", forecastTestAgri + "/"} {
		var name x509.HostnameError
		if _, err := r.b.forecastHTTP.RoundTrip(forecastTestGet(t, target)); !errors.As(err, &name) {
			t.Errorf("%s: %v, want x509.HostnameError", target, err)
		}
	}
	if got := r.lines(); len(got) != 0 {
		t.Errorf("requests over a connection for another name: %q", got)
	}
	if lookups.Load() != 0 {
		t.Errorf("%d name lookups", lookups.Load())
	}
}

// Off a device without a loopback target every path is refused before any
// dial, and the callers answer as offline.
func TestForecastWithoutTargetDialsNothing(t *testing.T) {
	lookups := weatherResolverBelt(t)
	zoneSharedTestLog(t)
	for _, c := range []struct {
		name    string
		hooks   bool
		root    bool
		refusal string
	}{
		{"test binary", false, false, "no alternate data root"},
		{"test hooks", true, false, "no alternate data root"},
		{"alternate data root", false, true, "no loopback target"},
	} {
		r := newForecastRig(t, forecastTestNames, func(http.ResponseWriter, *http.Request) {})
		root := ""
		if c.root {
			root = t.TempDir()
		}
		_, guard := newWeatherHTTP(c.hooks, true, root, func() string { return "" })
		r.b.forecastHTTP = newForecastHTTP(c.hooks, true, root, guard)
		summary, weather, warnings := r.run(t)
		zoneEnvTestWant(t, summary, map[string]string{"display.mode": `"local_fallback"`,
			"online.cacheStatus": `"miss"`, "forecast.cacheStatus": `"miss"`})
		if weather != nil || len(warnings) != 2 {
			t.Errorf("%s: dendrometer day %+v, warnings %q", c.name, weather, warnings)
		}
		if _, err := r.b.forecastHTTP.RoundTrip(forecastTestGet(t, "https://api.open-meteo.com/v1/forecast")); err == nil || !strings.Contains(err.Error(), c.refusal) {
			t.Errorf("%s: %v, want %q", c.name, err, c.refusal)
		}
		guard.close()
		// Login, Open-Meteo (current), login, Open-Meteo (forecast), bundle,
		// login, archive, and the direct request.
		want := weatherGuardCounts{Attempts: 8, Refused: 8}
		if got := guard.snapshot(); got != want {
			t.Errorf("%s: counts %+v, want %+v", c.name, got, want)
		}
		if c.root {
			if got := checkWeatherGuardLog(t, readWeatherGuardLog(t, root)); got != want {
				t.Errorf("%s: logged %+v, want %+v", c.name, got, want)
			}
		}
		if got := r.lines(); len(got) != 0 {
			t.Errorf("%s: requests %q", c.name, got)
		}
	}
	if lookups.Load() != 0 {
		t.Errorf("%d name lookups", lookups.Load())
	}
}

// OpenAgri may be plain http, as in 0.9.
func TestForecastPlainOpenAgriOverGuard(t *testing.T) {
	lookups := weatherResolverBelt(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Host != "openagri.test:8080" {
			t.Errorf("host %s", req.Host)
		}
		io.WriteString(w, `{"ok":true}`)
	}))
	defer server.Close()
	t.Setenv("OPENAGRI_WEATHER_URL", "http://openagri.test:8080")
	root := t.TempDir()
	guard := installWeatherGuard("go test binary", root, strings.TrimPrefix(server.URL, "http://"), time.Now)
	defer guard.close()
	b := &backend{forecastHTTP: newForecastHTTP(false, true, root, guard)}
	value, err := b.zoneForecastClient().request(t.Context(), http.MethodGet, "http://openagri.test:8080/api/data/weather/", http.Header{}, "")
	if err != nil || !value.Get("ok").Truthy() || lookups.Load() != 0 {
		t.Fatalf("%v %v, lookups %d", value, err, lookups.Load())
	}
}

// The limits of the three requestJson uses at f7466016.
func TestForecastClientLimits(t *testing.T) {
	b := &backend{}
	for name, c := range map[string]struct {
		client      forecastClient
		idle, whole time.Duration
	}{
		"facade":      {b.zoneForecastClient(), 10 * time.Second, 60 * time.Second},
		"bundle":      {b.zoneEnvSharedClient(), 5 * time.Second, 60 * time.Second},
		"dendrometer": {b.daWeatherClient(), 10 * time.Second, 15 * time.Second},
	} {
		if c.client.connect != 5*time.Second || c.client.idle != c.idle || c.client.whole != c.whole {
			t.Errorf("%s: connect %v, idle %v, whole %v", name, c.client.connect, c.client.idle, c.client.whole)
		}
	}
}

// Progress keeps a request alive past the idle limit and only the whole limit
// ends it; a stall at any stage, a cut body, a compressed body and a closed
// connection fail once, without a retry.
func TestForecastClientTiming(t *testing.T) {
	var hits sync.Map
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		count, _ := hits.LoadOrStore(req.URL.Path, new(atomic.Int32))
		count.(*atomic.Int32).Add(1)
		flush := func(text string) { io.WriteString(w, text); w.(http.Flusher).Flush() }
		stall := func() {
			select {
			case <-req.Context().Done():
			case <-release:
			}
		}
		switch req.URL.Path {
		case "/trickle", "/trickle-whole":
			flush("[0")
			for range 24 {
				select {
				case <-time.After(50 * time.Millisecond):
				case <-req.Context().Done():
					return
				}
				flush(",1")
			}
			flush("]")
		case "/no-headers":
			stall()
		case "/half-body":
			flush("[0")
			stall()
		case "/cut-body":
			w.Header().Set("Content-Length", "50")
			flush("[0")
			panic(http.ErrAbortHandler)
		case "/closed":
			panic(http.ErrAbortHandler)
		case "/gzip":
			w.Header().Set("Content-Encoding", "gzip")
			z := gzip.NewWriter(w)
			io.WriteString(z, "[0]")
			z.Close()
		default:
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	// Cleanups, not defers: the parallel subtests outlive this function.
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(release) })

	var dialer net.Dialer
	held := func(ctx context.Context, _, _ string) (net.Conn, error) { <-ctx.Done(); return nil, ctx.Err() }
	const long = 20 * time.Second
	unavailable := errors.New("status=503 reason=http_error")
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	for _, c := range []struct {
		path                 string
		dial                 func(context.Context, string, string) (net.Conn, error)
		ctx                  context.Context
		connect, idle, whole time.Duration
		want                 error
		hits                 int32
	}{
		// 1.2 s of progress under a 0.6 s idle limit.
		{path: "/trickle", idle: 600 * time.Millisecond, hits: 1},
		{path: "/trickle-whole", whole: 300 * time.Millisecond, want: errForecastTimeout, hits: 1},
		{path: "/no-headers", idle: 200 * time.Millisecond, want: errForecastTimeout, hits: 1},
		{path: "/half-body", idle: 200 * time.Millisecond, want: errForecastTimeout, hits: 1},
		{path: "/connect", dial: held, connect: 200 * time.Millisecond, want: errForecastTimeout},
		{path: "/cut-body", want: errForecastRequest, hits: 1},
		{path: "/closed", want: errForecastRequest, hits: 1},
		{path: "/gzip", want: errForecastBody, hits: 1},
		{path: "/unavailable", want: unavailable, hits: 1},
		{path: "/cancelled", ctx: cancelled, want: errForecastRequest},
	} {
		t.Run(c.path[1:], func(t *testing.T) {
			t.Parallel()
			pick := func(d time.Duration) time.Duration {
				if d == 0 {
					return long
				}
				return d
			}
			if c.dial == nil {
				c.dial = dialer.DialContext
			}
			if c.ctx == nil {
				c.ctx = context.Background()
			}
			transport := newWeatherTransport(nil, c.dial)
			defer transport.CloseIdleConnections()
			client := forecastClient{transport, pick(c.connect), pick(c.idle), pick(c.whole)}
			started := time.Now()
			value, err := client.request(c.ctx, http.MethodGet, server.URL+c.path, http.Header{}, "")
			if fmt.Sprint(err) != fmt.Sprint(c.want) || c.want == nil && len(value.List) != 25 {
				t.Errorf("%v %v, want %v", value, err, c.want)
			}
			if took := time.Since(started); took > 10*time.Second {
				t.Errorf("took %v", took)
			}
			count := int32(0)
			if seen, ok := hits.Load(c.path); ok {
				count = seen.(*atomic.Int32).Load()
			}
			if count != c.hits {
				t.Errorf("%d requests, want %d", count, c.hits)
			}
		})
	}
}

// The only production assignment of forecastHTTP, once in runActive, after the
// guard it shares and before the timers and the HTTP server.
func TestForecastTransportChosenOnceBeforeTimers(t *testing.T) {
	fset := token.NewFileSet()
	assigned, constructed := map[string]int{}, map[string]int{}
	dialers := 0
	var value string
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	isField := func(e ast.Expr) bool {
		sel, ok := e.(*ast.SelectorExpr)
		return ok && sel.Sel.Name == "forecastHTTP"
	}
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.AssignStmt:
				for i, lhs := range n.Lhs {
					if !isField(lhs) {
						continue
					}
					assigned[name]++
					if len(n.Lhs) == len(n.Rhs) {
						var text strings.Builder
						printer.Fprint(&text, fset, n.Rhs[i])
						value = text.String()
					}
				}
			case *ast.KeyValueExpr:
				if key, ok := n.Key.(*ast.Ident); ok && key.Name == "forecastHTTP" {
					assigned[name+" literal"]++
				}
			case *ast.UnaryExpr:
				if n.Op == token.AND && isField(n.X) {
					assigned[name+" address"]++
				}
			case *ast.CallExpr:
				if id, ok := n.Fun.(*ast.Ident); ok && id.Name == "newForecastHTTP" {
					constructed[name]++
				}
			case *ast.SelectorExpr:
				if x, ok := n.X.(*ast.Ident); ok && x.Name == "net" && n.Sel.Name == "Dialer" && name == "forecast_transport.go" {
					dialers++
				}
			}
			return true
		})
	}
	if len(assigned) != 1 || assigned["main.go"] != 1 {
		t.Errorf("forecastHTTP assignments %v, want one in main.go", assigned)
	}
	if len(constructed) != 1 || constructed["main.go"] != 1 {
		t.Errorf("newForecastHTTP called from %v, want one call in main.go", constructed)
	}
	if want := `newForecastHTTP(b.testHooks, testing.Testing(), os.Getenv("OSI_EDGE_DATA_ROOT"), b.weatherGuard)`; value != want {
		t.Errorf("forecastHTTP is %s, want %s", value, want)
	}
	if dialers != 1 {
		t.Errorf("forecast_transport.go names net.Dialer %d times, want 1 (stock)", dialers)
	}
	data, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	last := -1
	for _, step := range []string{"newWeatherHTTP(", "newForecastHTTP(", "b.startTimers(ctx)", "server.ListenAndServe()"} {
		at := strings.Index(string(data), step)
		if at <= last {
			t.Errorf("%s is missing or out of order in runActive", step)
		}
		last = at
	}
}
