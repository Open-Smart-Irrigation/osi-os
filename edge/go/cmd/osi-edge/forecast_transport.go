package main

// The transport and client of the four provider paths of 0.9 at f7466016:
// current weather, forecasts and the OSI Server bundle (osi-zone-env
// http-facade.js requestJson) and the dendrometer's completed day
// (osi-dendro-analytics index.js requestJson). Both are Node http/https with
// the bundled roots: no proxy, no Accept-Encoding and no decompression, no
// redirect followed, no retry.
//
// It stands behind the dial guard of weather_transport.go: the same reason
// decides, and off a device the same guard instance, loopback target and log
// serve both transports. Without a guard in such a process every dial is
// refused; there is no fallback to the stock dialer.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"osi-edge/internal/jsvalue"
	"osi-edge/internal/noderoots"
)

// forecastProviderHosts are the fixed providers, https without a port.
var forecastProviderHosts = map[string]bool{
	"api.open-meteo.com":         true,
	"archive-api.open-meteo.com": true,
}

// forecastBundlePath is the one OSI Server resource this transport requests;
// the server may be reached under a base path.
var forecastBundlePath = regexp.MustCompile(`(?:^|/)api/v1/sync/gateways/[^/]+/environment-bundles$`)

// newForecastHTTP is the one construction runActive makes, after
// newWeatherHTTP, whose guard it shares (nil on a device).
func newForecastHTTP(testHooks, inTest bool, root string, guard *weatherDialGuard) *forecastRoundTripper {
	var dialer net.Dialer
	dial := dialer.DialContext
	if guard != nil || weatherGuardReason(testHooks, inTest, root) != "" {
		dial = guard.dialForecast
	}
	transport := newWeatherTransport(noderoots.Pool(), dial)
	transport.IdleConnTimeout = forecastAgentTimeout
	return &forecastRoundTripper{transport: transport, guard: guard}
}

// forecastRoundTripper refuses every request that is not one of the four
// paths, then hands it to the transport. RoundTrip follows no redirect.
type forecastRoundTripper struct {
	transport *http.Transport
	guard     *weatherDialGuard
}

// forecastAddressKey carries the approved host:port to the guard's dial.
type forecastAddressKey struct{}

func (f *forecastRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if !forecastRequestOrigin(req) {
		reason := "not a forecast origin: " + requestOrigin(req)
		f.guard.refuseRequest(reason)
		if req.Body != nil {
			req.Body.Close()
		}
		return nil, errors.New("forecast request refused: " + reason)
	}
	port := req.URL.Port()
	if port == "" {
		port = map[string]string{"http": "80", "https": "443"}[req.URL.Scheme]
	}
	address := net.JoinHostPort(req.URL.Hostname(), port)
	return f.transport.RoundTrip(req.WithContext(context.WithValue(req.Context(), forecastAddressKey{}, address)))
}

// forecastRequestOrigin allows the two Open-Meteo origins over https, the
// configured OpenAgri origins (http or https, as 0.9 takes them) and the OSI
// Server bundle under the cloud endpoint rule. zoneEnvFetchShared decides
// which server and token that request may carry.
func forecastRequestOrigin(req *http.Request) bool {
	u := req.URL
	if u == nil || u.Opaque != "" || u.Hostname() == "" || req.Host != "" && req.Host != u.Host {
		return false
	}
	if u.Scheme == "https" && u.User == nil && forecastProviderHosts[u.Host] {
		return true
	}
	for _, configured := range []string{os.Getenv("OPENAGRI_WEATHER_URL"), os.Getenv("OPENAGRI_WEATHER_BASE_URL")} {
		base, err := url.Parse(jsvalue.Trim(configured))
		if err == nil && (base.Scheme == "http" || base.Scheme == "https") && base.Scheme == u.Scheme && base.Host == u.Host {
			return true
		}
	}
	return req.Method == http.MethodGet && forecastBundlePath.MatchString(u.EscapedPath()) && zoneEnvCloudEndpoint(u)
}

// dialForecast is the guard's dial for the forecast transport: only the
// address RoundTrip approved for this request, and only to the loopback
// target. A nil guard refuses.
func (g *weatherDialGuard) dialForecast(ctx context.Context, network, address string) (net.Conn, error) {
	if g == nil {
		return nil, &net.OpError{Op: "dial", Net: network, Err: errWeatherGuard{"no guard installed"}}
	}
	unlisted := ""
	if approved, _ := ctx.Value(forecastAddressKey{}).(string); approved != address {
		unlisted = "not an approved forecast address: " + address
	}
	return g.dialTarget(ctx, network, address, unlisted)
}

// Node's https.globalAgent and http.globalAgent close an idle connection
// after 5 s, and the same 5 s socket timeout ends a connection attempt that
// has not connected, name lookup included. The request's own limit replaces
// it once the connection is up. Measured on Node 20.18.3 with the 0.9 code.
const forecastAgentTimeout = 5 * time.Second

// The facade has no overall deadline: a server that keeps sending holds the
// request open for as long as it likes. forecastCeiling is this backend's
// bound on that, the weather provider's deadline.
const forecastCeiling = weatherDeadline

// forecastMaxBody bounds an answer; 0.9 has no size limit.
const forecastMaxBody = 1 << 20

// Request errors carry a fixed category and at most a status: never a URL, a
// credential or a response body.
var (
	errForecastRequest = errors.New("status=none reason=request_failed")
	errForecastTimeout = errors.New("status=none reason=timeout")
	errForecastBody    = errors.New("status=none reason=invalid_response")
)

// forecastClient is one requestJson. connect limits a connection attempt,
// idle the time without progress on a connected socket, whole the exchange.
type forecastClient struct {
	transport            http.RoundTripper
	connect, idle, whole time.Duration
}

// request sends one request. A redirect is a failure like any other status,
// and an empty success body is the zero Value without an error.
func (c forecastClient) request(ctx context.Context, method, target string, header http.Header, body string) (jsvalue.Value, error) {
	none := jsvalue.Value{}
	ctx, stop := context.WithTimeout(ctx, c.whole)
	defer stop()
	ctx, abort := context.WithCancelCause(ctx)
	defer abort(nil)
	idle := time.AfterFunc(c.connect, func() { abort(errForecastTimeout) })
	defer idle.Stop()
	alive := func() { idle.Reset(c.idle) }
	traced := httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		// Also called before the transport tries another connection.
		GetConn: func(string) { idle.Reset(c.connect) },
		ConnectDone: func(_, _ string, err error) {
			if err == nil {
				alive()
			}
		},
		GotConn:              func(httptrace.GotConnInfo) { alive() },
		WroteRequest:         func(httptrace.WroteRequestInfo) { alive() },
		GotFirstResponseByte: alive,
	})
	failed := func() error {
		if cause := context.Cause(ctx); cause == errForecastTimeout || errors.Is(cause, context.DeadlineExceeded) {
			return errForecastTimeout
		}
		return errForecastRequest
	}
	request, err := http.NewRequestWithContext(traced, method, target, strings.NewReader(body))
	if err != nil {
		return none, errForecastRequest
	}
	if header != nil {
		request.Header = header.Clone()
	} else {
		request.Header = make(http.Header)
	}
	// Node sends no User-Agent of its own; an empty value keeps Go's off.
	request.Header["User-Agent"] = []string{""}
	response, err := c.transport.RoundTrip(request)
	if err != nil {
		return none, failed()
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return none, fmt.Errorf("status=%d reason=http_error", response.StatusCode)
	}
	alive()
	data, err := io.ReadAll(io.LimitReader(forecastBody{response.Body, alive}, forecastMaxBody+1))
	if err != nil {
		return none, failed()
	}
	if len(data) == 0 {
		return none, nil
	}
	if len(data) > forecastMaxBody {
		return none, errForecastBody
	}
	value, err := jsvalue.Parse(data)
	if err != nil {
		return none, errForecastBody
	}
	return value, nil
}

// forecastBody restarts the idle limit on every read that brings data.
type forecastBody struct {
	io.Reader
	alive func()
}

func (b forecastBody) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	if n > 0 {
		b.alive()
	}
	return n, err
}
