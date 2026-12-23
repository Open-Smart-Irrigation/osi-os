package main

// The production operations behind POST, DELETE and OPTIONS /api/account-link:
// osi-installation-helper at the pinned reference (readMqttConfig,
// writeMqttConfig, preflightAccountConfig, writeAccountJournal,
// removeAccountJournal, syncAccountDatabase, publishAccountRestart) and the
// private-target switch of al-link-validate. accountChanges owns the order of
// these steps, recovery and compensation; this file only performs them.
//
// The journal keeps the reference's file and JSON shape, so the farm-boot
// refusal, the cloud MQTT gate and the diagnostics read the same receipt.

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"osi-edge/internal/jsvalue"
)

const (
	accountJournalPath = "/data/db/osi-account-link-config.json"
	accountRequestDir  = "/var/run/osi-node-red-restart-requests"
)

// accountUCIKeys are MQTT_KEYS, in the order of accountMQTT's fields.
var accountUCIKeys = [4]string{"server_host", "mqtt_password", "mqtt_broker_url", "link_gateway_device_eui"}

// uciRunner runs one uci command. status is the exit status of a command that
// ran; err is set only when it could not run.
type uciRunner func(args ...string) (out string, status int, err error)

// execUCI is the image's uci binary, without a shell.
func execUCI(args ...string) (string, int, error) {
	out, err := exec.Command("uci", args...).Output()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return string(out), exit.ExitCode(), nil
	}
	if err != nil {
		return "", -1, err
	}
	return string(out), 0, nil
}

func (c *accountMQTT) options() [4]*sql.NullString {
	return [4]*sql.NullString{&c.host, &c.password, &c.broker, &c.gateway}
}

// fileAccountIO is accountConfigIO on UCI and the image's files. Paths go
// through imagePath, as the cloud MQTT gate and the diagnostics read them.
type fileAccountIO struct {
	uci uciRunner
	db  string // the farm database, flushed before a receipt is removed
}

// readConfig is readMqttConfig: status 1 is a missing option, any other
// failure aborts before the first write.
func (f *fileAccountIO) readConfig() (accountMQTT, error) {
	var c accountMQTT
	for i, option := range c.options() {
		out, status, err := f.uci("-q", "get", "osi-server.cloud."+accountUCIKeys[i])
		switch {
		case err == nil && status == 0:
			out = strings.TrimSuffix(out, "\n")
			*option = sql.NullString{String: strings.TrimSuffix(out, "\r"), Valid: true}
		case err == nil && status == 1:
		default:
			return accountMQTT{}, errors.New("Unable to read prior MQTT configuration")
		}
	}
	return c, nil
}

// writeConfig is writeMqttConfig without its readback, which
// accountChanges.persist performs. A missing option is deleted, an empty
// one stored empty.
func (f *fileAccountIO) writeConfig(c accountMQTT) error {
	failed := errors.New("Unable to persist or verify MQTT configuration")
	for _, key := range accountUCIKeys {
		if _, status, err := f.uci("-q", "revert", "osi-server.cloud."+key); err != nil || status > 1 {
			return failed
		}
	}
	for i, option := range c.options() {
		key := "osi-server.cloud." + accountUCIKeys[i]
		var status int
		var err error
		if option.Valid {
			_, status, err = f.uci("set", key+"="+option.String)
		} else if _, status, err = f.uci("-q", "delete", key); status == 1 {
			status = 0
		}
		if err != nil || status != 0 {
			return failed
		}
	}
	if _, status, err := f.uci("commit", "osi-server"); err != nil || status != 0 {
		return failed
	}
	return nil
}

// preflight is preflightAccountConfig: UCI answers, and the journal's
// directory takes a durable private file.
func (f *fileAccountIO) preflight() error {
	if _, err := f.readConfig(); err != nil {
		return err
	}
	probe := imagePath(accountJournalPath) + "." + uuid.NewString() + ".probe"
	file, err := os.OpenFile(probe, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	syncErr := file.Sync()
	closeErr := file.Close()
	removeErr := os.Remove(probe)
	if errors.Is(removeErr, fs.ErrNotExist) {
		removeErr = nil
	}
	return errors.Join(syncErr, closeErr, removeErr)
}

func syncDirectory(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}

// mqttJSON is one side of the receipt: every key, null for a missing option.
func mqttJSON(c accountMQTT) jsvalue.Value {
	v := jsvalue.Obj()
	for i, option := range c.options() {
		value := jsvalue.Nil()
		if option.Valid {
			value = jsvalue.Str(option.String)
		}
		v.Set(jsvalue.Property(accountUCIKeys[i], value))
	}
	return v
}

func mqttFromJSON(v jsvalue.Value) (accountMQTT, bool) {
	var c accountMQTT
	if v.Kind != jsvalue.Object {
		return c, false
	}
	for i, option := range c.options() {
		switch value := v.Get(accountUCIKeys[i]); value.Kind {
		case jsvalue.String:
			*option = sql.NullString{String: value.MustString(), Valid: true}
		case jsvalue.Null:
		default:
			return c, false
		}
	}
	return c, true
}

// encodeAccountJournal writes the reference's receipt: version, operation_id,
// marker (kind, username and, for a link, token, context, request_username
// and the saved reply), before, after and, once SQLite is durable,
// restart_pending.
func encodeAccountJournal(j accountJournal) ([]byte, error) {
	p := jsvalue.Property
	marker := jsvalue.Obj(p("kind", jsvalue.Str(j.kind)), p("username", jsvalue.Str(j.username)))
	if j.link != nil {
		marker.Set(p("token", jsvalue.Str(j.link.token)))
		marker.Set(p("context", j.link.peer.value()))
		marker.Set(p("request_username", jsvalue.Str(j.link.requested)))
		marker.Set(p("reply", j.link.reply))
	}
	v := jsvalue.Obj(p("version", jsvalue.Num(float64(j.version))), p("operation_id", jsvalue.Str(j.operation)),
		p("marker", marker), p("before", mqttJSON(j.before)), p("after", mqttJSON(j.after)))
	if j.restartPending {
		v.Set(p("restart_pending", jsvalue.Bool(true)))
	}
	return jsvalue.Stringify(v)
}

// decodeAccountJournal reads a receipt. One the reference would call invalid
// (no marker, before or after, or a field of the wrong type) answers version
// 0, which recovery refuses as an invalid journal and keeps.
func decodeAccountJournal(data []byte) (*accountJournal, error) {
	v, err := jsvalue.Parse(data)
	if err != nil || v.Kind != jsvalue.Object {
		return nil, errors.New("unreadable account journal")
	}
	j := &accountJournal{}
	text := func(x jsvalue.Value) (string, bool) {
		if x.Kind != jsvalue.String {
			return "", false
		}
		return x.MustString(), true
	}
	valid := true
	if version := v.Get("version"); version.Kind == jsvalue.Number && version.Num == 1 {
		j.version = 1
	}
	if id, ok := text(v.Get("operation_id")); ok {
		j.operation = id
	}
	marker := v.Get("marker")
	j.kind, _ = text(marker.Get("kind"))
	j.username, _ = text(marker.Get("username"))
	var ok bool
	if j.before, ok = mqttFromJSON(v.Get("before")); !ok {
		valid = false
	}
	if j.after, ok = mqttFromJSON(v.Get("after")); !ok {
		valid = false
	}
	j.restartPending = v.Get("restart_pending").Kind == jsvalue.Boolean && v.Get("restart_pending").Bool
	if j.kind == "link" {
		// request_username is absent when the flow had none (JSON drops undefined).
		peer := marker.Get("context")
		token, okToken := text(marker.Get("token"))
		requested, _ := text(marker.Get("request_username"))
		reply := marker.Get("reply")
		if peer.Kind != jsvalue.Object || !okToken || reply.Kind != jsvalue.Object {
			valid = false
		} else {
			j.link = &accountLinkReceipt{peer: accountPeerFrom(peer), token: token, requested: requested, reply: reply}
		}
	}
	if marker.Kind != jsvalue.Object || !valid {
		j.version = 0
	}
	return j, nil
}

func (f *fileAccountIO) loadJournal() (*accountJournal, error) {
	data, err := os.ReadFile(imagePath(accountJournalPath))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return decodeAccountJournal(data)
}

// saveJournal is writeAccountJournal: a private temporary file, flushed and
// renamed over the receipt, then the directory flushed.
func (f *fileAccountIO) saveJournal(j accountJournal) error {
	data, err := encodeAccountJournal(j)
	if err != nil {
		return err
	}
	target := imagePath(accountJournalPath)
	temporary := target + "." + uuid.NewString() + ".tmp"
	file, err := os.OpenFile(temporary, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer os.Remove(temporary) // gone after the rename
	_, writeErr := file.Write(data)
	if err := errors.Join(writeErr, file.Sync(), file.Close()); err != nil {
		return err
	}
	if err := os.Rename(temporary, target); err != nil {
		return err
	}
	return syncDirectory(filepath.Dir(target))
}

func (f *fileAccountIO) removeJournal() error {
	target := imagePath(accountJournalPath)
	if err := os.Remove(target); err != nil {
		return err
	}
	return syncDirectory(filepath.Dir(target))
}

// syncDatabase is syncAccountDatabase: the committed database and its WAL
// reach the disk before the receipt that could restore them goes.
func (f *fileAccountIO) syncDatabase() error {
	for _, path := range []string{f.db, f.db + "-wal"} {
		file, err := os.Open(path)
		if errors.Is(err, fs.ErrNotExist) && strings.HasSuffix(path, "-wal") {
			continue
		}
		if err != nil {
			return err
		}
		if err := errors.Join(file.Sync(), file.Close()); err != nil {
			return err
		}
	}
	return nil
}

// restartQueued: an account restart request the identity daemon has not
// consumed yet. An unreadable directory counts as one.
func (f *fileAccountIO) restartQueued() bool {
	entries, err := os.ReadDir(imagePath(accountRequestDir))
	if errors.Is(err, fs.ErrNotExist) {
		return false
	}
	if err != nil {
		return true
	}
	for _, entry := range entries {
		if accountRestartFile.MatchString(entry.Name()) {
			return true
		}
	}
	return false
}

// publishRestart is publishAccountRestart's file step: the private request
// directory, an exclusive temporary file and a rename the daemon sees whole.
func (f *fileAccountIO) publishRestart(name string, body jsvalue.Value) error {
	data, err := jsvalue.Stringify(body)
	if err != nil {
		return err
	}
	dir := imagePath(accountRequestDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	var suffix [16]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return err
	}
	final := filepath.Join(dir, name)
	temporary := fmt.Sprintf("%s.%x.tmp", final, suffix)
	file, err := os.OpenFile(temporary, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer os.Remove(temporary) // gone after the rename
	_, writeErr := file.Write(data)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return err
	}
	return os.Rename(temporary, final)
}

// allowPrivateTargets is al-link-validate's switch, read once at start:
// ALLOW_PRIVATE_SERVER_URLS or ALLOW_INSECURE_SERVER_URL (the first one set),
// else UCI osi-server.cloud.allow_private_target; 1, true or yes.
func allowPrivateTargets(uci uciRunner) bool {
	on := func(s string) bool {
		s = jsvalue.Lower(jsvalue.Trim(s))
		return s == "1" || s == "true" || s == "yes"
	}
	flag := os.Getenv("ALLOW_PRIVATE_SERVER_URLS")
	if flag == "" {
		flag = os.Getenv("ALLOW_INSECURE_SERVER_URL")
	}
	if on(flag) {
		return true
	}
	out, status, err := uci("-q", "get", "osi-server.cloud.allow_private_target")
	return err == nil && status == 0 && on(out)
}

// linkedOnlyPath is osi-cloud-http's LINKED_ONLY_PATHS: requests that carry
// gateway data or keep a gateway session alive.
var linkedOnlyPath = regexp.MustCompile(`(?:^|/)api/v1/sync/|(?:^|/)api/v2/journal/|(?:^|/)auth/refresh-sync(?:/|$)`)

var (
	errGatewayUnlinked = errors.New("Gateway is not linked to a cloud account; cloud sync request not sent")
	errAccountPending  = errors.New("Gateway account or identity change is pending a restart; cloud sync request not sent")
	errCloudScheme     = errors.New("A cloud address outside loopback must use TLS; relink the gateway with its https address")
)

// cloudGate is requestJsonIpv4's send-time refusal: a linked-only path
// needs the MQTT password and no pending account or identity work, read at
// send time; any cloud address outside loopback needs TLS.
type cloudGate struct {
	next http.RoundTripper
	busy func() bool
}

func (g cloudGate) RoundTrip(r *http.Request) (*http.Response, error) {
	if linkedOnlyPath.MatchString(r.URL.EscapedPath()) {
		if jsvalue.Trim(os.Getenv("DEVICE_MQTT_PASSWORD")) == "" {
			return nil, errGatewayUnlinked
		}
		if g.busy() {
			return nil, errAccountPending
		}
	}
	if !zoneEnvCloudEndpoint(r.URL) {
		return nil, errCloudScheme
	}
	return g.next.RoundTrip(r)
}

// newCloudTransport is osi-cloud-http's client: IPv4 only, HTTP/1.1, no
// proxy, TLS verified against roots (Node's bundled store in production).
// Redirects are never followed: callers use RoundTrip.
func newCloudTransport(roots *x509.CertPool, busy func() bool) http.RoundTripper {
	dialer := &net.Dialer{Timeout: 30 * time.Second}
	return cloudGate{busy: busy, next: &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, _, address string) (net.Conn, error) {
			return dialer.DialContext(ctx, "tcp4", address)
		},
		TLSClientConfig:     &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout: 30 * time.Second,
		MaxIdleConns:        4,
		IdleConnTimeout:     90 * time.Second,
	}}
}

// wireCloud gives runActive's backend the account-link operations and the
// cloud timers. One transport serves the link and every sync job.
func (b *backend) wireCloud(database string, roots *x509.CertPool) {
	files := &fileAccountIO{uci: execUCI, db: database}
	transport := newCloudTransport(roots, func() bool {
		return b.importHeld || b.accountChanges.active.Load() || diagnosticRestartPending()
	})
	b.accountChanges = &accountChanges{
		link:        &accountLinkIO{transport: transport, allowPrivate: allowPrivateTargets(execUCI), preflight: files.preflight},
		io:          files,
		now:         time.Now,
		operationID: uuid.NewString,
	}
	b.cloudJobs = &cloudJobs{transport: transport, clock: time.Now}
	// POST /api/sync/force and FORCE_EDGE_SYNC: the same gated transport,
	// never a request's credentials.
	b.forceSync = &forceAdapter{transport: transport}
	// A committed link or unlink names a new peer or none: fence the jobs
	// that started before it and end the cloud MQTT client, which runActive
	// starts after this call and never replaces.
	b.accountChanges.committed = func() {
		b.fences.accountCommitted()
		b.cloudJobs.accountCommitted()
		b.cloud.Retire()
	}
}

// cloudDialGate wraps the cloud MQTT client's dial check: every dial,
// reconnects included, needs the current link (cloudLinked).
func (b *backend) cloudDialGate(_ context.Context, beforeDial func() error) func() error {
	startedLinked := jsvalue.Trim(os.Getenv("DEVICE_MQTT_PASSWORD")) != ""
	return func() error {
		if err := beforeDial(); err != nil {
			return err
		}
		if !startedLinked || !b.cloudLinked() {
			return errGatewayUnlinked
		}
		return nil
	}
}
