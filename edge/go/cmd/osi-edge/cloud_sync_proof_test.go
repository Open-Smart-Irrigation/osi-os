package main

// The isolated HTTPS proof of item 4: a loopback TLS server on a random port
// stands in for the cloud. Its certificate is trusted only by the pool this
// test hands to the production transport, so verification stays on and no
// host or network setting is touched. Every identifier is synthetic.

import (
	"crypto/x509"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"osi-edge/internal/jsvalue"
)

const proofToken = "fixture-new" // the sync token linkAccepted issues

// proofRotated is the sync token an accepted bootstrap rotates to.
const proofRotated = "fixture-rotated"

// proofCloud records every request it receives and answers the link, the
// token refresh, the bootstrap, the outbox, the pending-command poll and the
// ACK flush.
// Anything else is 404.
type proofCloud struct {
	t        *testing.T
	srv      *httptest.Server
	mu       sync.Mutex
	requests []string
	acks     []string
	pending  string
	failures []string
}

func newProofCloud(t *testing.T) *proofCloud {
	t.Helper()
	c := &proofCloud{t: t, pending: "[]"}
	c.srv = httptest.NewUnstartedServer(http.HandlerFunc(c.serve))
	c.srv.Config.ErrorLog = log.New(io.Discard, "", 0) // refused handshakes
	c.srv.StartTLS()
	t.Cleanup(c.srv.Close)
	if u, err := url.Parse(c.srv.URL); err != nil || u.Hostname() != "127.0.0.1" {
		t.Fatalf("the stand-in cloud must listen on IPv4 loopback: %s", c.srv.URL)
	}
	return c
}

// trusted is a pool holding only the stand-in's certificate.
func (c *proofCloud) trusted() *x509.CertPool {
	pool := x509.NewCertPool()
	pool.AddCert(c.srv.Certificate())
	return pool
}

func (c *proofCloud) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.requests)
}

func (c *proofCloud) seen() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.requests...)
}

func (c *proofCloud) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	c.mu.Lock()
	c.requests = append(c.requests, r.Method+" "+r.URL.Path)
	pending := c.pending
	c.mu.Unlock()
	reply := func(code int, text string) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_, _ = io.WriteString(w, text)
	}
	fail := func(text string) {
		c.mu.Lock()
		c.failures = append(c.failures, text)
		c.mu.Unlock()
		reply(500, `{}`)
	}
	if r.Method == "POST" && r.URL.Path == "/auth/local-sync" {
		if r.Header.Get("Authorization") != "" {
			fail("link carries a bearer")
			return
		}
		reply(200, linkAccepted)
		return
	}
	if bearer := r.Header.Get("Authorization"); bearer != "Bearer "+proofToken && bearer != "Bearer "+proofRotated {
		fail("request without the linked bearer: " + r.URL.Path)
		return
	}
	v, _ := jsvalue.Parse(body)
	gateway := "/api/v1/sync/gateways/" + jwrTestGateway
	switch {
	case r.Method == "POST" && r.URL.Path == bootstrapPath:
		reply(200, `{"success":true,"token":"`+proofRotated+`"}`)
	case r.Method == "POST" && r.URL.Path == "/auth/refresh-sync":
		reply(200, `{"token":"`+proofRotated+`"}`)
	case r.Method == "POST" && r.URL.Path == cyclePath:
		var results []string
		for _, event := range v.Get("events").List {
			results = append(results, fmt.Sprintf(`{"eventUuid":%q,"status":"APPLIED"}`, event.Get("eventUuid").MustString()))
		}
		reply(200, `{"results":[`+strings.Join(results, ",")+`]}`)
	case r.Method == "GET" && r.URL.Path == gateway+"/pending-commands":
		reply(200, pending)
	case r.Method == "POST" && r.URL.Path == gateway+"/command-acks":
		var results []string
		for _, ack := range v.Get("acks").List {
			id := ack.Get("commandId").MustString()
			c.mu.Lock()
			c.acks = append(c.acks, id)
			c.mu.Unlock()
			results = append(results, fmt.Sprintf(`{"commandId":%q,"status":"ACKED"}`, id))
		}
		reply(200, `{"results":[`+strings.Join(results, ",")+`]}`)
	default:
		reply(404, `{"message":"not part of the proof"}`)
	}
}

// proofRig is an unlinked gateway whose backend has the production account
// adapter and cloud timers (wireCloud) over the stand-in's trust pool. UCI is
// the in-memory fake; journal and restart requests are real files under
// OSI_EDGE_DATA_ROOT.
type proofRig struct {
	*cycleRig
	cloud     *proofCloud
	uci       *fakeUCI
	root      string
	published []string
}

func newProofRig(t *testing.T, pool *x509.CertPool, cloud *proofCloud) *proofRig {
	t.Helper()
	h, _ := unlinkFixture(t)
	root := os.Getenv("OSI_EDGE_DATA_ROOT")
	if err := os.MkdirAll(filepath.Join(root, "data/db"), 0o700); err != nil {
		t.Fatal(err)
	}
	// No user is linked: the fixture's second user would otherwise be the
	// newest link ('a' sorts after any date) and win readOutboxPeer.
	historyRun(t, h.b, "DELETE FROM sync_link_state WHERE peer_node='cloud'", "DELETE FROM installation_identity", "UPDATE irrigation_zones SET gateway_device_eui=NULL",
		"UPDATE users SET server_url=NULL,server_sync_token=NULL,server_linked_at=NULL")
	t.Setenv("ALLOW_PRIVATE_SERVER_URLS", "1") // a loopback cloud is a private target
	p := &proofRig{cycleRig: h, cloud: cloud, root: root, uci: newFakeUCI(map[string]string{"server_host": "old.invalid"})}
	h.b.wireCloud(h.b.db.path, pool)
	files := &fileAccountIO{uci: p.uci.run, db: h.b.db.path}
	h.b.accountChanges.io = files
	h.b.accountChanges.link.preflight = files.preflight
	h.b.cloudJobs.publish = func(topic string, payload []byte) error {
		p.published = append(p.published, topic+" "+string(payload))
		return nil
	}
	return p
}

func (p *proofRig) link(status int) jsvalue.Value {
	p.t.Helper()
	body := strings.Replace(linkInput, "https://Cloud.invalid:443/path/?omit=1#fragment", p.cloud.srv.URL, 1)
	return p.postAccount(body, status)
}

func (p *proofRig) tick(names ...string) {
	p.t.Helper()
	for _, name := range names {
		if err := p.b.tick(p.t.Context(), name); err != nil {
			p.t.Fatalf("%s: %v", name, err)
		}
	}
}

func (p *proofRig) requestFiles() []string {
	p.t.Helper()
	return paFiles(p.t, filepath.Join(p.root, accountRequestDir))
}

// restart stands for the identity daemon: it consumes the account request
// and the new process starts with the stored MQTT password.
func (p *proofRig) restart(password string) {
	p.t.Helper()
	for _, name := range p.requestFiles() {
		if err := os.Remove(filepath.Join(p.root, accountRequestDir, name)); err != nil {
			p.t.Fatal(err)
		}
	}
	p.t.Setenv("DEVICE_MQTT_PASSWORD", password)
}

func (p *proofRig) silent(stage string, before, published int) {
	p.t.Helper()
	p.tick(cloudTimers...)
	if n := p.cloud.count(); n != before {
		p.t.Fatalf("%s: the cloud received %v", stage, p.cloud.seen()[before:])
	}
	if len(p.published) != published {
		p.t.Fatalf("%s: heartbeat published %v", stage, p.published[published:])
	}
	if p.b.cloudLinked() || p.b.cloudDialGate(p.t.Context(), func() error { return nil })() == nil {
		p.t.Fatalf("%s: the cloud MQTT dial is open", stage)
	}
}

func TestCloudSyncProofHTTPS(t *testing.T) {
	cloud := newProofCloud(t)
	p := newProofRig(t, cloud.trusted(), cloud)

	// Unlinked: a stored broker without a current password cannot dial.
	t.Setenv("DEVICE_MQTT_PASSWORD", "")
	p.silent("unlinked", 0, 0)

	jwrWant(t, p.link(200), linkOK)
	if got := cloud.seen(); len(got) != 1 || got[0] != "POST /auth/local-sync" {
		t.Fatal("link requests", got)
	}
	for key, want := range map[string]string{"server_host": "broker.invalid", "mqtt_password": "fixture-broker", "mqtt_broker_url": "wss://Broker.invalid:443/mqtt", "link_gateway_device_eui": jwrTestGateway} {
		if got, ok := p.uci.get(key); !ok || got != want {
			t.Fatalf("UCI %s = %q, want %q", key, got, want)
		}
	}
	if _, err := os.Stat(filepath.Join(p.root, accountJournalPath)); !os.IsNotExist(err) {
		t.Fatal("the receipt must be gone after publication", err)
	}
	if files := p.requestFiles(); len(files) != 1 || !accountRestartFile.MatchString(files[0]) || !strings.HasPrefix(files[0], "account_link-") {
		t.Fatal("restart request", files)
	}
	p.check("SELECT count(*) FROM sync_link_state WHERE peer_node='cloud' AND linked=1 AND server_url='"+cloud.srv.URL+"'", "1")

	// Until the daemon restarts the service, the old process sends nothing.
	p.silent("restart pending", 1, 0)

	p.restart("fixture-broker")
	p.seed("proof-row")
	p.queueAck("queued-1", `{"commandId":"queued-1","status":"ACKED"}`, 0)
	applied := jwrDB(t, p.b, "SELECT count(*) FROM applied_commands")
	cloud.mu.Lock()
	cloud.pending = `[{"commandId":41,"commandType":"SET_NAME","eventUuid":"synthetic-event","payload":{"name":"synthetic"}}]`
	cloud.mu.Unlock()

	// The seeded row is delivered and acknowledged over verified TLS.
	p.tick("sync-outbox-flush")
	p.check("SELECT count(*) FROM sync_outbox WHERE event_uuid='proof-row' AND delivered_at IS NOT NULL AND rejected_at IS NULL", "1")
	t.Logf("receipt: seeded outbox row delivered over verified TLS and marked from the APPLIED answer (%d requests so far)", cloud.count())

	// The verified poll dispatches its one command. The registry refuses an
	// unknown type: one terminal ledger row, one queued answer and one MQTT
	// notice, and no other effect.
	p.tick("sync-pending-commands")
	jwrWant(t, p.b.cloudJobs.prior(), "1", "lastPendingCommandCount")
	p.check("SELECT count(*) FROM applied_commands WHERE command_id<>'41'", applied)
	p.check("SELECT result||' '||json_extract(result_detail,'$.reason') FROM applied_commands WHERE command_id='41'", "REJECTED_PERMANENT unknown_command_type")
	p.check("SELECT count(*) FROM command_ack_outbox WHERE command_id='41' AND delivered_at IS NULL", "1")
	if len(p.published) != 1 || !strings.HasPrefix(p.published[0], "devices/"+jwrTestGateway+"/command_ack {\"commandId\":41,") {
		t.Fatal("command ACK notice", p.published)
	}
	t.Logf("poll: lastPendingCommandCount=%s; the unknown type was refused once, ledgered and queued",
		jwrJSON(t, p.b.cloudJobs.prior(), "lastPendingCommandCount"))

	// The ACK flush sends the answer queued before the run and the refusal.
	p.tick("command-ack-flush")
	cloud.mu.Lock()
	acks := append([]string(nil), cloud.acks...)
	cloud.mu.Unlock()
	if len(acks) != 2 || acks[0] != "queued-1" || acks[1] != "41" {
		t.Fatal("acknowledged", acks)
	}
	p.check("SELECT count(*) FROM command_ack_outbox WHERE command_id IN ('queued-1','41') AND delivered_at IS NOT NULL", "2")
	p.check("SELECT count(*) FROM command_ack_outbox", "2")
	t.Logf("ack: %d acknowledgements sent and delivered", len(acks))

	// A second poll of the same delivery answers from the ledger only.
	p.tick("sync-pending-commands")
	p.check("SELECT count(*) FROM applied_commands WHERE command_id='41'", "1")

	p.tick("cloud-heartbeat")
	beat := len(p.published) - 1
	if !strings.HasPrefix(p.published[beat], "devices/"+jwrTestGateway+"/heartbeat {\"deviceEui\":\""+jwrTestGateway+"\"") {
		t.Fatal("heartbeat", p.published)
	}
	if err := p.b.cloudDialGate(t.Context(), func() error { return nil })(); err != nil {
		t.Fatal("a linked gateway may dial", err)
	}
	cloud.mu.Lock()
	failures := append([]string(nil), cloud.failures...)
	cloud.mu.Unlock()
	if len(failures) != 0 {
		t.Fatal(failures)
	}
	sent := cloud.count()

	// Unlink stops all traffic: while the restart is pending, and after it
	// with the stale password and broker still in the environment.
	p.unlink(p.admin, 200)
	if files := p.requestFiles(); len(files) != 1 || !strings.HasPrefix(files[0], "account_unlink-") {
		t.Fatal("unlink restart request", files)
	}
	for _, key := range accountUCIKeys {
		if got, _ := p.uci.get(key); got != "" {
			t.Fatalf("UCI %s still %q", key, got)
		}
	}
	p.silent("unlink pending", sent, beat+1)
	p.restart("") // the daemon reloads the cleared UCI password
	p.seed("after-unlink")
	p.silent("unlinked after restart", sent, beat+1)
	p.check("SELECT count(*) FROM sync_outbox WHERE event_uuid='after-unlink' AND delivered_at IS NULL", "1")
	t.Logf("unlink: all eight timers ran twice afterwards; cloud requests stayed at %d, heartbeats at %d, MQTT dial refused, new row undelivered", cloud.count(), len(p.published))
}

// An untrusted certificate is refused at the handshake: nothing reaches the
// stand-in's handlers and nothing changes on the gateway.
func TestCloudSyncProofTLSRejected(t *testing.T) {
	cloud := newProofCloud(t)
	p := newProofRig(t, x509.NewCertPool(), cloud)
	p.link(502)
	if n := cloud.count(); n != 0 {
		t.Fatal("an unverified peer received", cloud.seen())
	}
	if got, _ := p.uci.get("server_host"); got != "old.invalid" {
		t.Fatal("UCI changed", got)
	}
	if files := p.requestFiles(); len(files) != 0 {
		t.Fatal("restart requested", files)
	}
	p.check("SELECT count(*) FROM sync_link_state WHERE peer_node='cloud' AND linked=1", "0")
	if _, err := os.Stat(filepath.Join(p.root, accountJournalPath)); !os.IsNotExist(err) {
		t.Fatal("receipt left", err)
	}
}

// cloudGate is requestJsonIpv4's refusal, read at send time.
func TestCloudGateRefusals(t *testing.T) {
	paRoot(t)
	busy := false
	var sent []string
	gate := cloudGate{busy: func() bool { return busy }, next: cfTransport(func(r *http.Request) (*http.Response, error) {
		sent = append(sent, r.URL.String())
		return cycleReply(200, "{}"), nil
	})}
	try := func(raw string) error {
		r, err := http.NewRequest("POST", raw, nil)
		if err != nil {
			t.Fatal(err)
		}
		_, err = gate.RoundTrip(r)
		return err
	}
	t.Setenv("DEVICE_MQTT_PASSWORD", " ")
	for _, raw := range []string{"https://cloud.invalid/api/v1/sync/edge/events", "https://cloud.invalid/osi/api/v2/journal/x", "https://cloud.invalid/auth/refresh-sync"} {
		if !errors.Is(try(raw), errGatewayUnlinked) {
			t.Fatal("unlinked send", raw)
		}
	}
	// Linking and support work stay open to an unlinked gateway.
	for _, raw := range []string{"https://cloud.invalid/auth/local-sync", "https://cloud.invalid/api/v1/support/edge/work-requests", "https://cloud.invalid/auth/refresh-syncx"} {
		if err := try(raw); err != nil {
			t.Fatal(raw, err)
		}
	}
	t.Setenv("DEVICE_MQTT_PASSWORD", "fixture")
	busy = true
	if !errors.Is(try(cfServer+cyclePath), errAccountPending) {
		t.Fatal("account work pending")
	}
	busy = false
	if err := os.MkdirAll(filepath.Join(os.Getenv("OSI_EDGE_DATA_ROOT"), "var/run"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(imagePath(statsRestartPath), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", t.TempDir()) // no host uci for the private-target switch
	wired := &backend{}
	wired.wireCloud("", x509.NewCertPool())
	if r, _ := http.NewRequest("GET", cfServer+"/api/v1/sync/gateways/x/pending-commands", nil); r != nil {
		if _, err := wired.cloudJobs.transport.RoundTrip(r); !errors.Is(err, errAccountPending) {
			t.Fatal("the identity sentinel must block the production transport", err)
		}
	}
	if err := os.Remove(imagePath(statsRestartPath)); err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{"http://cloud.invalid/auth/local-sync", "http://10.1.2.3/api/v1/sync/edge/events"} {
		if !errors.Is(try(raw), errCloudScheme) {
			t.Fatal("plain http outside loopback", raw)
		}
	}
	if err := try("http://127.0.0.1:8080/api/v1/sync/edge/events"); err != nil {
		t.Fatal("loopback http", err)
	}
	if len(sent) != 4 {
		t.Fatal("sent", sent)
	}
}

// linkedProofRig is a proofRig after a verified link and the daemon restart.
func linkedProofRig(t *testing.T) *proofRig {
	t.Helper()
	cloud := newProofCloud(t)
	p := newProofRig(t, cloud.trusted(), cloud)
	p.link(200)
	p.restart("fixture-broker")
	return p
}

// An existing directory at the final filename makes the real rename fail
// even as root. Install it after the preflight reads and remove it before
// recovery, so the retry exercises the original file adapter.
type blockedAccountFile struct {
	accountConfigIO
	t       *testing.T
	restart bool
}

func (f blockedAccountFile) block(path string) func() {
	f.t.Helper()
	if err := os.Mkdir(path, 0o700); err != nil {
		f.t.Fatal(err)
	}
	return func() {
		if err := os.Remove(path); err != nil {
			f.t.Fatal(err)
		}
	}
}

func (f blockedAccountFile) saveJournal(j accountJournal) error {
	if !f.restart {
		defer f.block(imagePath(accountJournalPath))()
	}
	return f.accountConfigIO.saveJournal(j)
}

func (f blockedAccountFile) publishRestart(name string, body jsvalue.Value) error {
	if f.restart {
		defer f.block(filepath.Join(imagePath(accountRequestDir), name))()
	}
	return f.accountConfigIO.publishRestart(name, body)
}

func (p *proofRig) wantUCI(host string) {
	p.t.Helper()
	if got, _ := p.uci.get("server_host"); got != host {
		p.t.Fatalf("UCI server_host = %q, want %q", got, host)
	}
}

// The receipt cannot be written: the unlink is refused before anything
// changes, and succeeds once the obstruction is removed.
func TestAccountFilesJournalFailure(t *testing.T) {
	p := linkedProofRig(t)
	files := p.b.accountChanges.io
	p.b.accountChanges.io = blockedAccountFile{files, t, false}
	jwrWant(t, p.unlink(p.admin, 500), `"Unable to save the account-link recovery journal"`, "message")
	p.wantUCI("broker.invalid")
	p.check("SELECT count(*) FROM sync_link_state WHERE peer_node='cloud' AND linked=1", "1")
	if files := p.requestFiles(); len(files) != 0 {
		t.Fatal("restart requested", files)
	}
	p.b.accountChanges.io = files
	p.unlink(p.admin, 200)
	p.wantUCI("")
}

// The restart request cannot be published: the unlink is applied, its
// receipt stays, and a retry publishes the request and removes the receipt.
func TestAccountFilesRestartFailure(t *testing.T) {
	p := linkedProofRig(t)
	files := p.b.accountChanges.io
	p.b.accountChanges.io = blockedAccountFile{files, t, true}
	v := p.unlink(p.admin, 503)
	jwrWant(t, v, `"account_restart_pending"`, "reason")
	jwrWant(t, v, "true", "applied")
	p.wantUCI("")
	p.check("SELECT count(*) FROM sync_link_state WHERE peer_node='cloud' AND linked=1", "0")
	j, err := p.b.accountChanges.io.loadJournal()
	if err != nil || j == nil || j.kind != "disconnect" || !j.restartPending {
		t.Fatalf("receipt %+v, %v", j, err)
	}
	if !p.b.accountChanges.restartPending() || p.b.cloudLinked() {
		t.Fatal("a kept receipt must hold the cloud work")
	}
	p.b.accountChanges.io = files
	p.unlink(p.admin, 200)
	if files := p.requestFiles(); len(files) != 1 || !strings.HasPrefix(files[0], "account_unlink-") {
		t.Fatal("restart request", files)
	}
	if j, err := p.b.accountChanges.io.loadJournal(); err != nil || j != nil {
		t.Fatal("receipt left", j, err)
	}
}

// A change interrupted before its commit leaves an unstamped receipt. The
// next request restores the prior configuration, publishes a restart and
// removes the receipt; the new change waits for that restart.
func TestAccountFilesInterruptedChange(t *testing.T) {
	p := linkedProofRig(t)
	username := jwrDB(t, p.b, "SELECT username FROM users WHERE id=1")
	before, err := p.b.accountChanges.io.readConfig()
	if err != nil {
		t.Fatal(err)
	}
	empty := sql.NullString{Valid: true}
	if err := p.b.accountChanges.io.saveJournal(accountJournal{version: 1, operation: "op-1", kind: "disconnect", username: username,
		before: before, after: accountMQTT{empty, empty, empty, empty}}); err != nil {
		t.Fatal(err)
	}
	// The crash came after the configuration write.
	if err := p.b.accountChanges.io.writeConfig(accountMQTT{empty, empty, empty, empty}); err != nil {
		t.Fatal(err)
	}
	if !p.b.accountChanges.restartPending() || p.b.cloudLinked() {
		t.Fatal("an unresolved receipt must hold the cloud work")
	}
	jwrWant(t, p.unlink(p.admin, 503), `"account_restart_queued"`, "reason")
	p.wantUCI("broker.invalid")
	if stored, _ := p.b.accountChanges.io.readConfig(); stored != before {
		t.Fatalf("restored %+v, want %+v", stored, before)
	}
	p.check("SELECT count(*) FROM sync_link_state WHERE peer_node='cloud' AND linked=1", "1")
	if files := p.requestFiles(); len(files) != 1 || files[0] != "account_unlink-6f702d31.json" {
		t.Fatal("restart request", files)
	}
	if j, err := p.b.accountChanges.io.loadJournal(); err != nil || j != nil {
		t.Fatal("receipt left", j, err)
	}
	p.restart("fixture-broker")
	p.unlink(p.admin, 200)
	p.wantUCI("")
}

// processRestart is the service restart after the daemon's: flow state and
// the delivery lease are memory and start empty.
func (p *proofRig) processRestart() {
	p.t.Helper()
	j := p.b.cloudJobs
	j.mu.Lock()
	j.state, j.following = jsvalue.Value{}, false
	j.mu.Unlock()
	p.b.outboxDelivery = outboxDelivery{}
}

// Only HTTP waits for relink. MQTT continues under the current EUI.
var rolloverHeld = []string{"sync-outbox-flush", "sync-pending-commands", "command-ack-flush", "sync-history-batch", "sync-history-manifest", "cloud-heartbeat"}

// A genuine EUI rollover over verified TLS: the gateway was linked under
// its previous EUI and now runs under a stable new one. Bootstrap migrates
// and sends; the cloud's success is refused locally as stale and the
// migration stays pending. HTTP stays silent even after a restart clears
// the pause. Relinking resumes delivery and polling.
func TestCloudSyncProofRollover(t *testing.T) {
	p := linkedProofRig(t)
	cloud := p.cloud
	const cursorAndToken = "SELECT coalesce((SELECT last_full_backfill_at FROM sync_cursor WHERE peer_node='cloud'),'none')||' '||coalesce((SELECT server_sync_token FROM users WHERE server_url IS NOT NULL),'')"
	historyRun(t, p.b,
		"UPDATE sync_link_state SET gateway_device_eui='"+rolloverFrom+"' WHERE peer_node='cloud'",
		"UPDATE installation_identity SET current_gateway_device_eui='"+rolloverFrom+"'",
		"UPDATE irrigation_zones SET gateway_device_eui='"+rolloverFrom+"' WHERE id=1")
	p.seed("held-row")
	p.queueAck("held-ack", `{"commandId":"held-ack","status":"ACKED"}`, 0)
	before := jwrDB(t, p.b, cursorAndToken)
	sent := cloud.count()

	p.tick("sync-bootstrap")
	if got := cloud.seen()[sent:]; len(got) != 1 || got[0] != "POST "+bootstrapPath {
		t.Fatal("rollover bootstrap requests", got)
	}
	state := p.b.cloudJobs.prior()
	jwrWant(t, state, "409", "lastError", "statusCode")
	jwrWant(t, state, "true", "gatewayMigrationPendingBootstrap")
	jwrWant(t, state, "true", "gatewayMigrationPaused")
	p.check(cursorAndToken, before)
	p.check(bootstrapZoneGateway, jwrTestGateway)
	t.Log("rollover: bootstrap sent once, its 2xx refused locally as stale 409; cursor and token unchanged; migration pending and paused")

	held := func(stage string) {
		t.Helper()
		sent := cloud.count()
		prior := len(p.published)
		p.tick(rolloverHeld...)
		if n := cloud.count(); n != sent {
			t.Fatalf("%s: the cloud received %v", stage, cloud.seen()[sent:])
		}
		if len(p.published) != prior+1 || !strings.HasPrefix(p.published[prior], "devices/"+jwrTestGateway+"/heartbeat ") {
			t.Fatalf("%s: heartbeat published %v", stage, p.published)
		}
		if err := p.b.cloudDialGate(t.Context(), func() error { return nil })(); err != nil {
			t.Fatalf("%s: MQTT dial blocked: %v", stage, err)
		}
		p.check("SELECT count(*) FROM sync_outbox WHERE event_uuid='held-row' AND delivered_at IS NULL AND rejected_at IS NULL", "1")
		p.check("SELECT count(*) FROM command_ack_outbox WHERE command_id='held-ack' AND delivered_at IS NULL AND last_error IS NULL", "1")
		p.check("SELECT gateway_device_eui FROM sync_link_state WHERE peer_node='cloud'", rolloverFrom)
	}
	held("paused")
	p.processRestart()
	if p.b.cloudJobs.prior().Get("gatewayMigrationPaused").Truthy() {
		t.Fatal("the restart kept the pause")
	}
	held("locally clear")
	t.Logf("held: outbox, poll, ACK, history batch, manifest sent nothing and MQTT heartbeat continued while paused and after a restart cleared the pause; row and ACK pending, link unchanged (%d requests)", cloud.count())

	sent = cloud.count()
	jwrWant(t, p.link(200), linkOK)
	if got := cloud.seen()[sent:]; len(got) != 1 || got[0] != "POST /auth/local-sync" {
		t.Fatal("relink requests", got)
	}
	p.check("SELECT gateway_device_eui FROM sync_link_state WHERE peer_node='cloud' AND linked=1", jwrTestGateway)
	ack := jwrDB(t, p.b, "SELECT CASE WHEN delivered_at IS NULL THEN 'pending' ELSE 'closed' END||' '||coalesce(last_error,'') FROM command_ack_outbox WHERE command_id='held-ack'")
	p.restart("fixture-broker")
	p.processRestart()

	p.tick("sync-bootstrap")
	state = p.b.cloudJobs.prior()
	if state.Get("lastBootstrapSuccessAt").Kind != jsvalue.String {
		t.Fatal("bootstrap after the relink", jwrJSON(t, state))
	}
	p.check("SELECT server_sync_token FROM users WHERE server_url IS NOT NULL", proofRotated)
	cloud.mu.Lock()
	cloud.pending = `[{"commandId":"cloud-cmd-2","commandType":"SET_NAME","eventUuid":"synthetic-event-2","payload":{"name":"synthetic"}}]`
	cloud.mu.Unlock()
	p.tick("sync-outbox-flush", "sync-pending-commands", "cloud-heartbeat")
	p.check("SELECT count(*) FROM sync_outbox WHERE event_uuid='held-row' AND delivered_at IS NOT NULL", "1")
	jwrWant(t, p.b.cloudJobs.prior(), "1", "lastPendingCommandCount")
	// The new account's poll is dispatched: the registry refuses the unknown
	// type. A non-numeric delivery ID is ledgered but never queued for REST.
	p.check("SELECT count(*) FROM command_ack_outbox WHERE command_id='cloud-cmd-2'", "0")
	p.check("SELECT result FROM applied_commands WHERE command_id='cloud-cmd-2'", "REJECTED_PERMANENT")
	if len(p.published) != 4 || !strings.HasPrefix(p.published[2], "devices/"+jwrTestGateway+"/command_ack {\"commandId\":\"cloud-cmd-2\"") ||
		!strings.HasPrefix(p.published[3], "devices/"+jwrTestGateway+"/heartbeat ") {
		t.Fatal("heartbeat", p.published)
	}
	cloud.mu.Lock()
	failures := append([]string(nil), cloud.failures...)
	cloud.mu.Unlock()
	if len(failures) != 0 {
		t.Fatal(failures)
	}
	t.Logf("relink: link path set the current EUI (queued ACK after it: %s); after the restart bootstrap was accepted, the held row delivered, one command polled, refused and notified, one heartbeat published", ack)
}
