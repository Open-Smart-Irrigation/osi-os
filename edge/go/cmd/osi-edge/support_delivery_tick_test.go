package main

// Item 11a: support-delivery-tick through the real timer entry (b.tick) and
// the production cloud transport (newCloudTransport). A loopback TLS server
// stands in for every support endpoint. Its certificate names the default
// host and 127.0.0.1 and is trusted only by the pool these tests hand to the
// transport. The harness dial rule (supportGuard) runs before the
// transport's own dial: it maps the default host to the stand-in where a
// test asks for that, and refuses every address that is not a literal
// loopback IP, before any DNS lookup or dial. Every request, URL and payload
// is synthetic.

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/iotest"
	"time"

	"osi-edge/internal/jsvalue"
)

const (
	supportDefaultHost = "server.opensmartirrigation.org"
	supportEndpoint    = "/api/v1/support/edge/work-requests"
)

var errSupportGuard = errors.New("harness: non-loopback address refused before DNS and dial")

// supportStandIn records every request: Host, path and the request_id of
// the body. reply answers each one; block, when set, holds the answer until
// it is closed.
type supportStandIn struct {
	t        *testing.T
	srv      *httptest.Server
	pool     *x509.CertPool
	mu       sync.Mutex
	requests []string
	reply    func(r *http.Request) (int, string, string) // code, body, Location
	entered  chan struct{}
	block    chan struct{}
	// other serves the paths that are not the support endpoint (the link).
	other http.Handler
}

func newSupportStandIn(t *testing.T) *supportStandIn {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	root := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Support Stand-in Root"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true,
		BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	rootDER, err := x509.CreateCertificate(rand.Reader, root, root, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	rootCert, _ := x509.ParseCertificate(rootDER)
	leafKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	leaf := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: supportDefaultHost},
		DNSNames: []string{supportDefaultHost}, IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	leafDER, err := x509.CreateCertificate(rand.Reader, leaf, rootCert, &leafKey.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	s := &supportStandIn{t: t, pool: x509.NewCertPool(), reply: func(*http.Request) (int, string, string) { return 202, supportAccepted, "" }}
	s.pool.AddCert(rootCert)
	s.srv = httptest.NewUnstartedServer(http.HandlerFunc(s.serve))
	s.srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	s.srv.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{leafDER}, PrivateKey: leafKey}}}
	s.srv.StartTLS()
	t.Cleanup(s.srv.Close)
	if u, err := url.Parse(s.srv.URL); err != nil || u.Hostname() != "127.0.0.1" {
		t.Fatalf("the stand-in must listen on IPv4 loopback: %s", s.srv.URL)
	}
	return s
}

func (s *supportStandIn) serve(w http.ResponseWriter, r *http.Request) {
	if !strings.HasSuffix(r.URL.Path, supportEndpoint) && s.other != nil {
		s.other.ServeHTTP(w, r)
		return
	}
	body, _ := io.ReadAll(r.Body)
	v, _ := jsvalue.Parse(body)
	id := ""
	if v.Kind == jsvalue.Object {
		id = dispatchText(v.Get("request_id"))
	}
	s.mu.Lock()
	s.requests = append(s.requests, fmt.Sprintf("%s %s %s auth=%q id=%s", r.Method, r.Host, r.URL.Path, r.Header.Get("Authorization"), id))
	reply, entered, block := s.reply, s.entered, s.block
	s.mu.Unlock()
	if entered != nil {
		select {
		case entered <- struct{}{}:
		default:
		}
	}
	if block != nil {
		<-block
	}
	code, text, location := reply(r)
	if location != "" {
		w.Header().Set("Location", location)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, _ = io.WriteString(w, text)
}

func (s *supportStandIn) seen() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.requests...)
}

func (s *supportStandIn) answer(code int, body string) {
	s.mu.Lock()
	s.reply = func(*http.Request) (int, string, string) { return code, body, "" }
	s.mu.Unlock()
}

// supportGuard is the harness dial rule on a production cloud transport.
type supportGuard struct {
	mu         sync.Mutex
	mapDefault bool
	standIn    string // host:port of the stand-in
	dials      []string
	refused    []string
}

func (g *supportGuard) install(t *testing.T, tr http.RoundTripper) {
	t.Helper()
	gate, ok := tr.(cloudGate)
	if !ok {
		t.Fatalf("not the gated cloud transport: %T", tr)
	}
	inner, ok := gate.next.(*http.Transport)
	if !ok {
		t.Fatalf("not an http.Transport: %T", gate.next)
	}
	if inner.Proxy != nil {
		t.Fatal("the cloud transport consults a proxy")
	}
	dial := inner.DialContext
	inner.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		g.mu.Lock()
		target := address
		if g.mapDefault && address == supportDefaultHost+":443" {
			target = g.standIn
		}
		host, _, err := net.SplitHostPort(target)
		ip, perr := netip.ParseAddr(host)
		if err != nil || perr != nil || !ip.IsLoopback() {
			g.refused = append(g.refused, address)
			g.mu.Unlock()
			return nil, errSupportGuard
		}
		g.dials = append(g.dials, address)
		g.mu.Unlock()
		// The production dial, with a literal loopback address only.
		return dial(ctx, network, target)
	}
}

func (g *supportGuard) take() (dials, refused []string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	dials, refused = g.dials, g.refused
	g.dials, g.refused = nil, nil
	return
}

// supportTickRig is a filed support request on a backend whose cloud jobs
// use the production transport behind the guard and a controlled clock.
type supportTickRig struct {
	grantFixture
	t     *testing.T
	cloud *supportStandIn
	guard *supportGuard
	now   time.Time
}

func newSupportTickRig(t *testing.T) *supportTickRig {
	t.Helper()
	for _, name := range []string{"OSI_CLOUD_SERVER_URL", "OSI_CLOUD_REST_TIMEOUT_MS", "HTTPS_PROXY", "HTTP_PROXY", "ALL_PROXY", "https_proxy", "http_proxy", "all_proxy", "NO_PROXY", "no_proxy"} {
		t.Setenv(name, "")
	}
	r := &supportTickRig{grantFixture: filedSupport(t), t: t, cloud: newSupportStandIn(t)}
	r.now = r.b.supportReads.now()
	r.guard = &supportGuard{mapDefault: true, standIn: strings.TrimPrefix(r.cloud.srv.URL, "https://")}
	r.restart()
	return r
}

// restart is a new process: fresh cloud jobs, so an empty sync_state and an
// empty retry map, over the same database.
func (r *supportTickRig) restart() {
	r.t.Helper()
	tr := newCloudTransport(r.cloud.pool, func() bool { return false })
	r.guard.install(r.t, tr)
	r.b.cloudJobs = &cloudJobs{transport: tr, clock: func() time.Time { return r.now }}
}

func (r *supportTickRig) tick() {
	r.t.Helper()
	if err := r.b.tick(r.t.Context(), "support-delivery-tick"); err != nil {
		r.t.Fatal(err)
	}
	if jwrDB(r.t, r.b, `SELECT count(*) FROM sync_outbox WHERE op='WORK_REQUEST_SUBMITTED' AND
(delivered_at IS NOT NULL OR rejected_at IS NOT NULL OR retry_count<>0)`) != "0" {
		r.t.Fatal("support tick marked the generic outbox")
	}
}

func (r *supportTickRig) status() string {
	r.t.Helper()
	return jwrDB(r.t, r.b, "SELECT local_status||':'||ifnull(cloud_status,'-') FROM improvement_requests WHERE request_uuid=?", supportTestID)
}

func (r *supportTickRig) retries() int {
	return r.b.cloudJobs.supportRetries[supportTestID].count
}

// The 0.9 inject: every 300 s, the first run one period after start
// (once: false), outside the eight sync timers, without the tick's read
// lock.
func TestSupportDeliveryTickRegistered(t *testing.T) {
	timer := timers["support-delivery-tick"]
	if timer == nil || timer.period != 300*time.Second || timer.boot != 0 || timer.next != nil || !timer.ownLocks {
		t.Fatalf("%+v", timer)
	}
	for _, name := range cloudTimers {
		if name == "support-delivery-tick" {
			t.Fatal("the support timer is not one of the eight sync timers")
		}
	}
	data := readHarnessTimers(t)
	entry := data.Get("support-delivery-tick")
	if entry.Get("node-red").MustString() != "support-delivery-tick" || entry.Get("cadence").MustString() != "300 s" {
		t.Fatalf("timers.json %s", jwrJSON(t, entry))
	}
}

// A backend without the production adapter sends nothing and keeps no
// retry state.
func TestSupportDeliveryTickIdleWithoutAdapter(t *testing.T) {
	if err := (&backend{}).tick(t.Context(), "support-delivery-tick"); err != nil {
		t.Fatal(err)
	}
	g := filedSupport(t)
	before := historyPreferenceChangeCount(t, g.b)
	for _, j := range []*cloudJobs{nil, {clock: time.Now}} {
		g.b.cloudJobs = j
		if err := g.b.tick(t.Context(), "support-delivery-tick"); err != nil {
			t.Fatal(err)
		}
		if j != nil && j.supportRetries != nil {
			t.Fatal("retry state without a transport")
		}
	}
	if historyPreferenceChangeCount(t, g.b) != before || jwrDB(t, g.b, "SELECT local_status FROM improvement_requests") != "QUEUED" {
		t.Fatal("idle tick changed rows")
	}
}

// Endpoint selection through the timer: users.server_url (newest link),
// then sync_state server_url, then serverUrl, then OSI_CLOUD_SERVER_URL,
// then the default host, which the guard maps to the stand-in.
func TestSupportDeliveryTickEndpoints(t *testing.T) {
	r := newSupportTickRig(t)
	r.cloud.answer(503, "{}")
	base := r.cloud.srv.URL
	host := strings.TrimPrefix(base, "https://")
	check := func(stage, wantHost, wantPrefix string) {
		t.Helper()
		wantDial := host
		if wantHost == supportDefaultHost {
			wantDial = supportDefaultHost + ":443"
		}
		before := len(r.cloud.seen())
		delete(r.b.cloudJobs.supportRetries, supportTestID)
		r.tick()
		got := r.cloud.seen()[before:]
		want := fmt.Sprintf("POST %s %s auth=\"\" id=%s", wantHost, wantPrefix+supportEndpoint, supportTestID)
		if len(got) != 1 || got[0] != want {
			t.Fatalf("%s: %v, want %s", stage, got, want)
		}
		dials, refused := r.guard.take()
		if len(refused) != 0 || len(dials) > 1 || len(dials) == 1 && dials[0] != wantDial {
			t.Fatalf("%s: dials %v refused %v", stage, dials, refused)
		}
		if r.status() != "QUEUED:-" || r.retries() != 1 {
			t.Fatalf("%s: %s retries %d", stage, r.status(), r.retries())
		}
		t.Logf("%s: %s", stage, got[0])
	}
	check("default", supportDefaultHost, "")
	t.Setenv("OSI_CLOUD_SERVER_URL", " "+base+"/env/// ")
	check("OSI_CLOUD_SERVER_URL", host, "/env")
	r.b.cloudJobs.merge(jwoTestParse(t, `{"serverUrl":"`+base+`/camel/"}`))
	check("sync_state.serverUrl", host, "/camel")
	r.b.cloudJobs.merge(jwoTestParse(t, `{"server_url":" `+base+`/snake// "}`))
	check("sync_state.server_url", host, "/snake")
	r.b.historyExec(t, `UPDATE users SET server_url='`+base+`/user'||id||'///',server_linked_at='2026-02-01'`)
	check("users.server_url", host, "/user2")
	r.b.historyExec(t, `UPDATE users SET server_linked_at='2026-03-01' WHERE id=1`)
	check("users.server_url newest link", host, "/user1")
}

// The fail-closed controls: no non-loopback address is dialled from the
// harness. The default host unmapped and every configured non-loopback
// source are refused before DNS and dial; plain http outside loopback is
// refused before the transport; a proxy setting is not consulted; a
// redirect is not followed. Each refusal is a network failure the worker
// retries, as 0.9 does.
func TestSupportDeliveryTickNeverDialsOut(t *testing.T) {
	r := newSupportTickRig(t)
	refusedOnce := func(stage string, wantRefused []string) {
		t.Helper()
		before := len(r.cloud.seen())
		delete(r.b.cloudJobs.supportRetries, supportTestID)
		r.tick()
		dials, refused := r.guard.take()
		if got := r.cloud.seen()[before:]; len(got) != 0 || len(dials) != 0 || strings.Join(refused, ",") != strings.Join(wantRefused, ",") {
			t.Fatalf("%s: requests %v dials %v refused %v", stage, got, dials, refused)
		}
		if r.status() != "QUEUED:-" || r.retries() != 1 {
			t.Fatalf("%s: %s retries %d", stage, r.status(), r.retries())
		}
		t.Logf("%s: refused %v; nothing dialled; row QUEUED, retry 1", stage, refused)
	}
	r.guard.mapDefault = false
	refusedOnce("default host unmapped", []string{supportDefaultHost + ":443"})
	t.Setenv("OSI_CLOUD_SERVER_URL", "https://support.example.invalid/base")
	refusedOnce("OSI_CLOUD_SERVER_URL non-loopback", []string{"support.example.invalid:443"})
	t.Setenv("OSI_CLOUD_SERVER_URL", "http://support.example.invalid")
	refusedOnce("OSI_CLOUD_SERVER_URL plain http", nil)
	t.Setenv("OSI_CLOUD_SERVER_URL", "")
	r.b.cloudJobs.merge(jwoTestParse(t, `{"server_url":"https://state.example.invalid:8443"}`))
	refusedOnce("sync_state non-loopback", []string{"state.example.invalid:8443"})
	r.b.historyExec(t, `UPDATE users SET server_url='https://linked.example.invalid',server_linked_at='2026-02-01' WHERE id=1`)
	refusedOnce("users.server_url non-loopback", []string{"linked.example.invalid:443"})
	r.b.historyExec(t, `UPDATE users SET server_url=NULL,server_linked_at=NULL`)
	r.restart() // empty sync_state

	// A proxy setting is never consulted: the request goes straight to the
	// mapped stand-in.
	r.guard.mapDefault = true
	for _, name := range []string{"HTTPS_PROXY", "HTTP_PROXY", "ALL_PROXY", "https_proxy", "http_proxy", "all_proxy"} {
		t.Setenv(name, "http://proxy.example.invalid:3128")
	}
	r.cloud.answer(503, "{}")
	r.tick()
	if dials, refused := r.guard.take(); len(dials) != 1 || dials[0] != supportDefaultHost+":443" || len(refused) != 0 {
		t.Fatalf("proxy: dials %v refused %v", dials, refused)
	}
	if got := r.cloud.seen(); len(got) != 1 || !strings.HasPrefix(got[0], "POST "+supportDefaultHost+" "+supportEndpoint) {
		t.Fatal("proxy", got)
	}
	t.Log("proxy variables set: no proxy dial; one request to the mapped stand-in")

	// A redirect answer is a retry; its target is never requested.
	r.cloud.mu.Lock()
	r.cloud.reply = func(*http.Request) (int, string, string) {
		return 302, "{}", "https://redirect.example.invalid/elsewhere"
	}
	r.cloud.mu.Unlock()
	r.now = r.now.Add(time.Hour)
	r.tick()
	dials, refused := r.guard.take()
	if got := r.cloud.seen(); len(got) != 2 || len(refused) != 0 || len(dials) > 1 {
		t.Fatalf("redirect: requests %v dials %v refused %v", got, dials, refused)
	}
	if r.status() != "QUEUED:-" || r.retries() != 2 {
		t.Fatal("redirect", r.status(), r.retries())
	}
	t.Log("302 to a non-loopback host: not followed; retry 2")
}

// Backoff on the controlled clock through the timer, then acceptance; later
// ticks and a restart never send a SUBMITTED request again.
func TestSupportDeliveryTickBackoffAndDuplicates(t *testing.T) {
	r := newSupportTickRig(t)
	r.cloud.answer(503, "{}")
	r.tick()
	sent := func() int { return len(r.cloud.seen()) }
	if sent() != 1 || r.retries() != 1 {
		t.Fatal("first attempt", sent(), r.retries())
	}
	for i, minutes := range []int{10, 20, 40, 60, 60} {
		r.now = r.now.Add(time.Duration(minutes)*time.Minute - time.Millisecond)
		r.tick()
		if sent() != i+1 {
			t.Fatalf("early retry after %d min: %d", minutes, sent())
		}
		r.now = r.now.Add(time.Millisecond)
		r.tick()
		if sent() != i+2 || r.retries() != i+2 {
			t.Fatalf("deadline after %d min: %d retries %d", minutes, sent(), r.retries())
		}
	}
	t.Logf("backoff: windows 10, 20, 40, 60, 60 min held to the millisecond; %d requests", sent())

	// A restart drops the in-memory retry state, as a Node-RED restart drops
	// flow context: the queued request goes out at the first tick.
	r.restart()
	r.tick()
	if sent() != 7 || r.retries() != 1 {
		t.Fatal("restart resend", sent(), r.retries())
	}
	t.Log("restart: retry map empty; the QUEUED request was sent at the first tick")

	r.now = r.now.Add(time.Hour)
	r.cloud.answer(202, supportAccepted)
	r.tick()
	if sent() != 8 || r.status() != "SUBMITTED:SUBMITTED" || len(r.b.cloudJobs.supportRetries) != 0 {
		t.Fatal("accepted", sent(), r.status(), r.b.cloudJobs.supportRetries)
	}
	for range 3 {
		r.now = r.now.Add(5 * time.Minute)
		r.tick()
	}
	r.restart()
	r.tick()
	if sent() != 8 || r.status() != "SUBMITTED:SUBMITTED" {
		t.Fatal("duplicate", sent(), r.status())
	}
	t.Log("accepted: SUBMITTED; three later ticks and a restart sent nothing more")
}

// A tick that is still waiting on the cloud holds no write-gate read lock,
// and a second tick of the same timer is skipped, not queued.
func TestSupportDeliveryTickNoOverlap(t *testing.T) {
	r := newSupportTickRig(t)
	r.cloud.mu.Lock()
	r.cloud.entered, r.cloud.block = make(chan struct{}, 1), make(chan struct{})
	r.cloud.mu.Unlock()
	// A failure must release the held answer, or the stand-in's Close
	// waits on it for good.
	release := sync.OnceFunc(func() { close(r.cloud.block) })
	defer release()
	done := make(chan error, 1)
	go func() { done <- r.b.tick(context.Background(), "support-delivery-tick") }()
	select {
	case <-r.cloud.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("no request")
	}
	locked := make(chan struct{})
	go func() {
		r.b.writes.Lock()
		r.b.writes.Unlock()
		close(locked)
	}()
	select {
	case <-locked:
	case <-time.After(10 * time.Second):
		t.Fatal("the tick holds the write gate's read lock across its request")
	}
	if err := r.b.tick(t.Context(), "support-delivery-tick"); err != nil {
		t.Fatal(err)
	}
	if len(r.cloud.seen()) != 1 {
		t.Fatal("overlapping tick sent", r.cloud.seen())
	}
	release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if len(r.cloud.seen()) != 1 || r.status() != "SUBMITTED:SUBMITTED" {
		t.Fatal(r.cloud.seen(), r.status())
	}
	t.Log("overlap: the second tick was skipped while the first waited; a writer was not blocked")
}

// The three unlinked cases of the 0.9 source, over the production account
// link, unlink and restart path (newProofRig) and the same stand-in, which
// also answers the link. 0.9 selects QUEUED requests without a link check,
// unlink clears users.server_url and restarts Node-RED and deletes no
// request, and the retry map is flow context, lost at the restart.
func TestSupportDeliveryTickUnlinked(t *testing.T) {
	for _, name := range []string{"OSI_CLOUD_SERVER_URL", "HTTPS_PROXY", "HTTP_PROXY", "ALL_PROXY", "https_proxy", "http_proxy", "all_proxy"} {
		t.Setenv(name, "")
	}
	s := newSupportStandIn(t)
	cloud := &proofCloud{t: t, pending: "[]", srv: s.srv}
	s.other = http.HandlerFunc(cloud.serve)
	p := newProofRig(t, s.pool, cloud)
	host := strings.TrimPrefix(s.srv.URL, "https://")
	guard := &supportGuard{mapDefault: true, standIn: host}
	guard.install(t, p.b.cloudJobs.transport)
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	p.b.cloudJobs.clock = func() time.Time { return now }
	const queuedID = "24681357-2468-4468-8468-246813572468"
	id := supportTestID
	p.b.supportReads = &supportRuntime{now: func() time.Time { return now }, requestID: func() string { return id },
		entropy: func() (data [32]byte) { return }, env: jwoTestParse(t, `{"DEVICE_EUI":"0016C001F1000001"}`)}
	t.Setenv("DEVICE_MQTT_PASSWORD", "")
	status := func(id string) string {
		return jwrDB(t, p.b, "SELECT local_status||':'||ifnull(cloud_status,'-') FROM improvement_requests WHERE request_uuid=?", id)
	}
	// wantDial is the one new connection the tick opens, or "" for none:
	// the first POST after a restart dials, a POST on a kept connection
	// does not, and nothing is refused.
	expect := func(stage, wantDial string, want ...string) {
		t.Helper()
		p.tick("support-delivery-tick")
		got := s.seen()
		s.mu.Lock()
		s.requests = nil
		s.mu.Unlock()
		dials, refused := guard.take()
		if len(refused) != 0 || strings.Join(dials, ",") != wantDial {
			t.Fatalf("%s: dials %v refused %v, want dial %q", stage, dials, refused, wantDial)
		}
		if strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Fatalf("%s: %q, want %q", stage, got, want)
		}
		t.Logf("%s: %d support requests %v, dials %v", stage, len(got), got, dials)
	}
	defaultDial := supportDefaultHost + ":443"
	post := func(h, id string) string {
		return fmt.Sprintf("POST %s %s auth=\"\" id=%s", h, supportEndpoint, id)
	}

	// Empty queue: nothing sent, nothing written.
	changes, outbox := historyPreferenceChangeCount(t, p.b), jwrDB(t, p.b, "SELECT count(*) FROM sync_outbox")
	expect("unlinked, empty queue", "")
	if historyPreferenceChangeCount(t, p.b) != changes || jwrDB(t, p.b, "SELECT count(*) FROM sync_outbox") != outbox {
		t.Fatal("an empty tick wrote rows")
	}

	// A request filed while unlinked goes to the default host, once.
	supportPost(t, p.grantFixture, p.admin, supportForm, 201)
	expect("unlinked, new submission", defaultDial, post(supportDefaultHost, supportTestID))
	expect("unlinked, next tick", "")
	if status(supportTestID) != "SUBMITTED:SUBMITTED" {
		t.Fatal(status(supportTestID))
	}

	// Linked after the restart: a request filed now goes to the linked
	// cloud, which is down.
	jwrWant(t, p.link(200), linkOK)
	p.restart("fixture-broker")
	supportProcessRestart(p)
	// The link itself dials the stand-in once over the same transport; the
	// restart then drops that connection.
	if dials, refused := guard.take(); strings.Join(dials, ",") != host || len(refused) != 0 {
		t.Fatalf("link and restart: dials %v refused %v on the cloud transport", dials, refused)
	}
	id = queuedID
	supportPost(t, p.grantFixture, p.admin, supportForm, 201)
	s.answer(503, "{}")
	expect("linked, cloud down", host, post(host, queuedID))
	if status(queuedID) != "QUEUED:-" || p.b.cloudJobs.supportRetries[queuedID].count != 1 {
		t.Fatal("linked attempt", status(queuedID))
	}

	// Unlink: the link is gone, the request and its outbox row stay. Until
	// the restart the retry state stays too, as flow context does.
	p.unlink(p.admin, 200)
	p.check("SELECT count(*) FROM users WHERE server_url IS NOT NULL AND server_url<>''", "0")
	p.check("SELECT count(*) FROM sync_outbox WHERE event_uuid='work-request-"+queuedID+"'", "1")
	now = now.Add(5 * time.Minute)
	expect("unlink pending, inside the backoff window", "")

	// After the restart the request queued before the unlink goes to the
	// default host at the first tick, once.
	p.restart("")
	supportProcessRestart(p)
	s.answer(202, supportAccepted)
	expect("unlinked after restart, request queued before the unlink", defaultDial, post(supportDefaultHost, queuedID))
	expect("unlinked after restart, next tick", "")
	if status(queuedID) != "SUBMITTED:SUBMITTED" || status(supportTestID) != "SUBMITTED:SUBMITTED" {
		t.Fatal(status(queuedID), status(supportTestID))
	}
	cloud.mu.Lock()
	failures := append([]string(nil), cloud.failures...)
	cloud.mu.Unlock()
	if len(failures) != 0 || strings.Join(cloud.seen(), ",") != "POST /auth/local-sync" {
		t.Fatal("stand-in", failures, cloud.seen())
	}
}

// supportProcessRestart drops what a process restart drops: sync_state,
// the support retry map and the cloud transport's open connections.
func supportProcessRestart(p *proofRig) {
	p.processRestart()
	p.b.cloudJobs.supportRetries = nil
	p.b.cloudJobs.transport.(cloudGate).next.(*http.Transport).CloseIdleConnections()
}

// readHarnessTimers parses edge/harness/timers.json.
func readHarnessTimers(t *testing.T) jsvalue.Value {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "..", "harness", "timers.json"))
	if err != nil {
		t.Fatal(err)
	}
	v, err := jsvalue.Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// supportLogWriter is a log destination for the warning tests.
type supportLogWriter func([]byte) (int, error)

func (f supportLogWriter) Write(p []byte) (int, error) { return f(p) }

// captureWarnings puts each support worker log line into the stand-in's
// request list, so its order against the requests shows, with the retry
// count the line's request has when the line is written. log.Printf runs
// on the tick's goroutine, so reading the retry map here is not a race.
func (r *supportTickRig) captureWarnings() {
	r.t.Helper()
	prior, flags := log.Writer(), log.Flags()
	log.SetFlags(0)
	log.SetOutput(supportLogWriter(func(p []byte) (int, error) {
		line := strings.TrimRight(string(p), "\n")
		if strings.HasPrefix(line, "Support delivery") {
			id, _, _ := strings.Cut(strings.TrimPrefix(line, "Support delivery failed for "), ":")
			count := -1
			if j := r.b.cloudJobs; j != nil {
				count = j.supportRetries[id].count
			}
			r.cloud.mu.Lock()
			r.cloud.requests = append(r.cloud.requests, fmt.Sprintf("log %s [retry %d]", line, count))
			r.cloud.mu.Unlock()
		}
		return len(p), nil
	}))
	r.t.Cleanup(func() {
		log.SetOutput(prior)
		log.SetFlags(flags)
	})
}

func (r *supportTickRig) take() []string {
	r.cloud.mu.Lock()
	defer r.cloud.mu.Unlock()
	got := r.cloud.requests
	r.cloud.requests = nil
	return got
}

// fileSecond files a second synthetic request, newer than the first.
func (r *supportTickRig) fileSecond(id string) {
	r.t.Helper()
	r.b.supportReads.requestID = func() string { return id }
	supportPost(r.t, r.grantFixture, r.admin, supportForm, 201)
	r.b.historyExec(r.t, `UPDATE improvement_requests SET created_at=CASE WHEN request_uuid='`+supportTestID+`' THEN '2026-01-01 00:00:00' ELSE '2026-01-01 00:00:01' END`)
}

const supportSecondID = "24681357-2468-4468-8468-246813572468"

func supportPost2(id string) string {
	return fmt.Sprintf("POST %s %s auth=\"\" id=%s", supportDefaultHost, supportEndpoint, id)
}

// A tick that finds the previous one still running is skipped (Go's
// TryLock; CTO ruling, item 11a). It sends nothing, writes nothing and
// leaves every retry entry, count and last attempt, as it was. The next
// tick picks the work up.
func TestSupportDeliveryTickSkipKeepsRetryState(t *testing.T) {
	r := newSupportTickRig(t)
	r.captureWarnings()
	r.fileSecond(supportSecondID)
	t0 := r.now
	want := map[string]supportRetry{supportTestID: {count: 2, lastAttempt: t0}}
	r.b.cloudJobs.supportRetries = map[string]supportRetry{supportTestID: {count: 2, lastAttempt: t0}}
	r.cloud.mu.Lock()
	r.cloud.entered, r.cloud.block = make(chan struct{}, 1), make(chan struct{})
	r.cloud.mu.Unlock()
	release := sync.OnceFunc(func() { close(r.cloud.block) })
	defer release()

	// The first tick skips the first request (20 min window) and holds on
	// the second one's answer.
	done := make(chan error, 1)
	go func() { done <- r.b.tick(context.Background(), "support-delivery-tick") }()
	select {
	case <-r.cloud.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("no request")
	}
	if got := r.take(); len(got) != 1 || got[0] != supportPost2(supportSecondID) {
		t.Fatal("first tick", got)
	}
	// The first request is due now. A second tick that ran would send it
	// and send the second request again.
	r.now = t0.Add(20 * time.Minute)
	before := historyPreferenceChangeCount(t, r.b)
	skipped := make(chan error, 1)
	go func() { skipped <- r.b.tick(context.Background(), "support-delivery-tick") }()
	select {
	case err := <-skipped:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		release()
		t.Fatal("the overlapping tick waited for the running one instead of skipping")
	}
	if got := r.take(); len(got) != 0 {
		t.Fatal("skipped tick sent or logged", got)
	}
	if fmt.Sprint(r.b.cloudJobs.supportRetries) != fmt.Sprint(want) || historyPreferenceChangeCount(t, r.b) != before {
		t.Fatal("skipped tick changed state", r.b.cloudJobs.supportRetries)
	}
	t.Logf("skipped tick: no request, no row, retry state %v", r.b.cloudJobs.supportRetries)

	release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	status := func(id string) string {
		return jwrDB(t, r.b, "SELECT local_status FROM improvement_requests WHERE request_uuid=?", id)
	}
	if status(supportSecondID) != "SUBMITTED" || status(supportTestID) != "QUEUED" || fmt.Sprint(r.b.cloudJobs.supportRetries) != fmt.Sprint(want) {
		t.Fatal("first tick", status(supportSecondID), status(supportTestID), r.b.cloudJobs.supportRetries)
	}

	// Recovery: the next tick sends the due request once.
	r.tick()
	if got := r.take(); len(got) != 1 || got[0] != supportPost2(supportTestID) || status(supportTestID) != "SUBMITTED" || len(r.b.cloudJobs.supportRetries) != 0 {
		t.Fatal("recovery", got, status(supportTestID), r.b.cloudJobs.supportRetries)
	}
	r.tick()
	if got := r.take(); len(got) != 0 {
		t.Fatal("after recovery", got)
	}
	t.Log("recovery: the next tick sent the due request once; retry state empty")
}

// 0.9 warns 'Support delivery failed for <id>: <message>' after storing the
// retry when its request or its status write throws. Go writes the same
// line at the same point, with one of a fixed set of texts.
func TestSupportDeliveryTickWarnings(t *testing.T) {
	line := func(id, message string) string {
		return "log Support delivery failed for " + id + ": " + message + " [retry 1]"
	}
	tlsRefusal := "A cloud address outside loopback must use TLS; relink the gateway with its https address"
	cases := []struct {
		name  string
		setup func(r *supportTickRig)
		want  func(r *supportTickRig, got []string) bool
	}{
		{"connection refused by the harness", func(r *supportTickRig) { r.guard.mapDefault = false },
			func(r *supportTickRig, got []string) bool {
				return len(got) == 1 && got[0] == line(supportTestID, "transport error")
			}},
		{"plain http outside loopback", func(r *supportTickRig) { r.t.Setenv("OSI_CLOUD_SERVER_URL", "http://support.example.invalid") },
			func(r *supportTickRig, got []string) bool {
				return len(got) == 1 && got[0] == line(supportTestID, tlsRefusal)
			}},
		{"unsupported protocol", func(r *supportTickRig) { r.t.Setenv("OSI_CLOUD_SERVER_URL", "ftp://127.0.0.1") },
			func(r *supportTickRig, got []string) bool {
				return len(got) == 1 && got[0] == line(supportTestID, "Unsupported cloud REST protocol")
			}},
		{"status write fails", func(r *supportTickRig) {
			r.b.historyExec(r.t, `CREATE TRIGGER synthetic_status_fail BEFORE UPDATE ON improvement_requests BEGIN SELECT RAISE(ABORT, 'synthetic status write failure'); END`)
		}, func(r *supportTickRig, got []string) bool {
			return len(got) == 2 && got[0] == supportPost2(supportTestID) && got[1] == line(supportTestID, "answer not stored")
		}},
	}
	for _, tc := range cases {
		r := newSupportTickRig(t)
		r.b.historyExec(t, `UPDATE improvement_requests SET contact_email='test@example.invalid'`)
		r.captureWarnings()
		tc.setup(r)
		r.tick()
		got := r.take()
		r.guard.take()
		if !tc.want(r, got) || r.retries() != 1 || r.status() != "QUEUED:-" {
			t.Fatalf("%s: %q retries %d %s", tc.name, got, r.retries(), r.status())
		}
		secret := jwrDB(t, r.b, "SELECT status_secret_hash FROM improvement_requests")
		for _, l := range got {
			if strings.HasPrefix(l, "log ") && (strings.Contains(l, "test@example.invalid") || strings.Contains(l, secret) || strings.Contains(l, "/api/") || strings.Contains(l, "Example request")) {
				t.Fatalf("%s: the line carries request data: %s", tc.name, l)
			}
		}
		t.Logf("%s: %q", tc.name, got)
	}

	// The request timed out after the configured time.
	r := newSupportTickRig(t)
	r.captureWarnings()
	t.Setenv("OSI_CLOUD_REST_TIMEOUT_MS", "1000")
	r.cloud.mu.Lock()
	r.cloud.block = make(chan struct{})
	r.cloud.mu.Unlock()
	release := sync.OnceFunc(func() { close(r.cloud.block) })
	defer release()
	r.tick()
	release()
	if got := r.take(); len(got) != 2 || got[0] != supportPost2(supportTestID) || got[1] != line(supportTestID, "request timed out") {
		t.Fatalf("timeout: %q", got)
	}

	// The line comes after the failed request and before the next one.
	r = newSupportTickRig(t)
	r.captureWarnings()
	r.fileSecond(supportSecondID)
	r.b.historyExec(t, `CREATE TRIGGER synthetic_status_fail BEFORE UPDATE ON improvement_requests WHEN OLD.request_uuid='`+supportTestID+`' BEGIN SELECT RAISE(ABORT, 'synthetic status write failure'); END`)
	r.tick()
	got := r.take()
	if len(got) != 3 || got[0] != supportPost2(supportTestID) || !strings.HasPrefix(got[1], "log Support delivery failed for "+supportTestID+": ") || got[2] != supportPost2(supportSecondID) {
		t.Fatalf("order: %q", got)
	}
	t.Logf("order: %q", got)
}

// Whatever a failed request or its error holds, the line is a fixed text, and
// the report stays queued with its retry counted.
func TestSupportDeliveryTickPrivateErrors(t *testing.T) {
	fail := func(err error) cfTransport {
		return func(*http.Request) (*http.Response, error) { return nil, err }
	}
	wrap := func(err error) error { return fmt.Errorf("%s: %w", transportPrivate, err) }
	nested := func(err error) error {
		return &url.Error{Op: "Post", URL: "https://host/" + transportPrivate, Err: &net.OpError{Op: "dial", Net: transportPrivate, Err: wrap(err)}}
	}
	for _, tc := range []struct {
		name string
		tr   http.RoundTripper
		want string
	}{
		{"plain", fail(errors.New(transportPrivate)), "transport error"},
		{"wrapped", fail(wrap(errors.New(transportPrivate))), "transport error"},
		{"nested", fail(nested(errors.New(transportPrivate))), "transport error"},
		{"wrapped refusal", fail(wrap(syscall.ECONNREFUSED)), "connection refused"},
		{"nested reset", fail(nested(syscall.ECONNRESET)), "connection reset"},
		{"lookup", fail(nested(&net.DNSError{Err: transportPrivate, Name: transportPrivate, Server: transportPrivate})), "host name lookup failed"},
		{"certificate", fail(nested(x509.HostnameError{Certificate: &x509.Certificate{DNSNames: []string{transportPrivate}}, Host: transportPrivate})), "certificate does not match the host name"},
		{"broken body", cfTransport(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Body: io.NopCloser(io.MultiReader(strings.NewReader(transportPrivate), iotest.ErrReader(errors.New(transportPrivate))))}, nil
		}), errCloudReplyClosed.Error()},
		{"long body", cycleAnswer(200, strings.Repeat("PRIVATE ", 1<<18)), errCloudReplyTooLong.Error()},
		{"asks for a retry", cycleAnswer(503, `{"message":"PRIVATE"}`), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newSupportTickRig(t)
			r.captureWarnings()
			r.b.cloudJobs.transport = tc.tr
			r.tick()
			var want []string
			if tc.want != "" {
				want = []string{"log Support delivery failed for " + supportTestID + ": " + tc.want + " [retry 1]"}
			}
			if got := r.take(); !slices.Equal(got, want) {
				t.Fatalf("%q, want %q", got, want)
			}
			if r.status() != "QUEUED:-" || r.retries() != 1 || !r.b.cloudJobs.supportRetries[supportTestID].lastAttempt.Equal(r.now) {
				t.Fatalf("%s %+v", r.status(), r.b.cloudJobs.supportRetries)
			}
		})
	}

	// The failed write of an accepted answer.
	r := newSupportTickRig(t)
	r.captureWarnings()
	r.b.historyExec(t, `CREATE TRIGGER synthetic_status_fail BEFORE UPDATE ON improvement_requests BEGIN SELECT RAISE(ABORT, 'Bearer PRIVATE'); END`)
	r.tick()
	if got := r.take(); len(got) != 2 || got[1] != "log Support delivery failed for "+supportTestID+": answer not stored [retry 1]" || r.status() != "QUEUED:-" || r.retries() != 1 {
		t.Fatalf("%q %s %d", got, r.status(), r.retries())
	}
}

// Every path on which 0.9 does not warn stays silent: an answer that asks
// for a retry, a rejection, an acceptance, a tick inside the backoff
// window, an empty queue, a missing or invalid local payload.
func TestSupportDeliveryTickNoSpuriousWarnings(t *testing.T) {
	answers := []struct {
		code int
		body string
	}{{503, "{}"}, {500, "not json"}, {429, "{}"}, {200, `{"result":"rate_limited"}`}, {200, `{"retryable":true}`}, {302, "{}"},
		{404, "{}"}, {401, "{}"}, {403, "{}"}, {400, `{"error":"bad"}`}, {200, `{"result":"quarantined"}`}, {200, `{"result":"invalid"}`},
		{202, supportAccepted}, {200, `{"status":"duplicate"}`}}
	for _, a := range answers {
		r := newSupportTickRig(t)
		r.captureWarnings()
		r.cloud.answer(a.code, a.body)
		r.tick()
		r.tick() // inside the backoff window, or nothing left
		if got := r.take(); len(got) != 1 || got[0] != supportPost2(supportTestID) {
			t.Fatalf("%d %s: %q", a.code, a.body, got)
		}
	}
	r := newSupportTickRig(t)
	r.captureWarnings()
	r.b.historyExec(t, "UPDATE sync_outbox SET payload_json='[]' WHERE op='WORK_REQUEST_SUBMITTED'")
	r.tick()
	r.tick() // the row is rejected: the queue is empty
	if got := r.take(); len(got) != 0 || r.status() != "REJECTED:REJECTED" {
		t.Fatalf("invalid payload: %q %s", got, r.status())
	}
	r = newSupportTickRig(t)
	r.captureWarnings()
	r.b.historyExec(t, "UPDATE sync_outbox SET event_uuid='other' WHERE op='WORK_REQUEST_SUBMITTED'")
	for range 5 {
		r.now = r.now.Add(time.Hour)
		r.tick()
	}
	if got := r.take(); len(got) != 0 || r.status() != "REJECTED:REJECTED" {
		t.Fatalf("missing payload: %q %s", got, r.status())
	}
	t.Logf("%d answers, a backoff tick after each, an invalid and a missing payload: no warning", len(answers))
}
