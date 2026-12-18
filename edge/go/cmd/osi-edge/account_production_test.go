package main

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"osi-edge/internal/jsvalue"
)

// fakeUCI models the uci CLI the account operations call: quiet get with
// status 1 for a missing option, staged set/delete/revert, commit. Values are
// synthetic; nothing reaches the host's UCI.
type fakeUCI struct {
	mu        sync.Mutex
	committed map[string]string
	staged    map[string]*string
	calls     []string
	failOn    string // a call containing this text answers status 2
}

func newFakeUCI(values map[string]string) *fakeUCI {
	committed := map[string]string{}
	for k, v := range values {
		committed["osi-server.cloud."+k] = v
	}
	return &fakeUCI{committed: committed, staged: map[string]*string{}}
}

func (u *fakeUCI) run(args ...string) (string, int, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	line := strings.Join(args, " ")
	u.calls = append(u.calls, line)
	if u.failOn != "" && strings.Contains(line, u.failOn) {
		return "", 2, nil
	}
	a := args
	if len(a) > 0 && a[0] == "-q" {
		a = a[1:]
	}
	value := func(key string) (string, bool) {
		if v, ok := u.staged[key]; ok {
			if v == nil {
				return "", false
			}
			return *v, true
		}
		v, ok := u.committed[key]
		return v, ok
	}
	switch a[0] {
	case "get":
		v, ok := value(a[1])
		if !ok {
			return "", 1, nil
		}
		return v + "\n", 0, nil
	case "revert":
		delete(u.staged, a[1])
	case "set":
		key, v, _ := strings.Cut(a[1], "=")
		u.staged[key] = &v
	case "delete":
		if _, ok := value(a[1]); !ok {
			return "", 1, nil
		}
		u.staged[a[1]] = nil
	case "commit":
		for key, v := range u.staged {
			if v == nil {
				delete(u.committed, key)
			} else {
				u.committed[key] = *v
			}
		}
		u.staged = map[string]*string{}
	default:
		return "", 2, nil
	}
	return "", 0, nil
}

func (u *fakeUCI) get(key string) (string, bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	v, ok := u.committed["osi-server.cloud."+key]
	return v, ok
}

func paText(s string) sql.NullString { return sql.NullString{String: s, Valid: true} }

// paRoot is an image root with the account directories; OSI_EDGE_DATA_ROOT.
func paRoot(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	t.Setenv("OSI_EDGE_DATA_ROOT", root)
	if err := os.MkdirAll(filepath.Join(root, "data/db"), 0o700); err != nil {
		t.Fatal(err)
	}
	return root
}

func paFiles(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// The receipt keeps osi-installation-helper's file and JSON shape, which the
// farm boot refusal, the cloud MQTT gate and the diagnostics read.
func TestFileAccountJournalShape(t *testing.T) {
	root := paRoot(t)
	if got := filepath.Join(filepath.Dir("/data/db/farming.db"), "osi-account-link-config.json"); got != accountJournalPath {
		t.Fatalf("farm boot reads %s, the account adapter writes %s", got, accountJournalPath)
	}
	f := &fileAccountIO{uci: newFakeUCI(nil).run}
	p := jsvalue.Property
	reply := jsvalue.Obj(p("success", jsvalue.Bool(true)), p("serverUsername", jsvalue.Str("verified")))
	link := accountJournal{version: 1, operation: "op1", kind: "link", username: "farmer",
		before: accountMQTT{host: paText("old.invalid")},
		after:  accountMQTT{paText("cloud.invalid"), paText("fixture-broker"), paText("wss://cloud.invalid/mqtt"), paText(jwrTestGateway)},
		link:   &accountLinkReceipt{peer: accountPeer{"https://cloud.invalid", "73", jwrTestGateway, grantAdmin}, token: "fixture-new", requested: "sample", reply: reply}}
	if err := f.saveJournal(link); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, accountJournalPath)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"version":1,"operation_id":"op1","marker":{"kind":"link","username":"farmer","token":"fixture-new",` +
		`"context":{"server_url":"https://cloud.invalid","cloud_user_id":"73","gateway_device_eui":"` + jwrTestGateway + `","installation_uuid":"` + grantAdmin + `"},` +
		`"request_username":"sample","reply":{"success":true,"serverUsername":"verified"}},` +
		`"before":{"server_host":"old.invalid","mqtt_password":null,"mqtt_broker_url":null,"link_gateway_device_eui":null},` +
		`"after":{"server_host":"cloud.invalid","mqtt_password":"fixture-broker","mqtt_broker_url":"wss://cloud.invalid/mqtt","link_gateway_device_eui":"` + jwrTestGateway + `"}}`
	if string(data) != want {
		t.Fatalf("journal\n%s\nwant\n%s", data, want)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatal("journal mode", info.Mode(), err)
	}
	if names := paFiles(t, filepath.Dir(path)); len(names) != 1 {
		t.Fatal("temporary files left", names)
	}
	loaded, err := f.loadJournal()
	if err != nil || loaded.version != 1 || loaded.kind != "link" || loaded.before != link.before || loaded.after != link.after ||
		loaded.link.peer != link.link.peer || loaded.link.token != "fixture-new" || loaded.link.requested != "sample" || jwrJSON(t, loaded.link.reply) != jwrJSON(t, reply) {
		t.Fatalf("round trip %+v %v", loaded, err)
	}

	link.restartPending = true
	if err := f.saveJournal(link); err != nil {
		t.Fatal(err)
	}
	if loaded, _ := f.loadJournal(); !loaded.restartPending {
		t.Fatal("restart_pending lost")
	}
	if data, _ := os.ReadFile(path); !strings.HasSuffix(string(data), `,"restart_pending":true}`) {
		t.Fatal("restart_pending is the last field", string(data))
	}

	unlink := accountJournal{version: 1, operation: "op2", kind: "disconnect", username: "farmer", after: accountMQTT{paText(""), paText(""), paText(""), paText("")}}
	if err := f.saveJournal(unlink); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(path); !strings.Contains(string(data), `"marker":{"kind":"disconnect","username":"farmer"},"before":{"server_host":null`) {
		t.Fatal("disconnect marker", string(data))
	}
	if err := f.removeJournal(); err != nil {
		t.Fatal(err)
	}
	if j, err := f.loadJournal(); j != nil || err != nil {
		t.Fatal("journal not removed", j, err)
	}
	if !errorsIsNotExist(f.removeJournal()) {
		t.Fatal("removing a missing receipt is an error, as unlinkSync")
	}
}

func errorsIsNotExist(err error) bool { return err != nil && os.IsNotExist(err) }

// A receipt the reference would refuse is version 0, which recovery keeps.
func TestFileAccountJournalInvalid(t *testing.T) {
	root := paRoot(t)
	f := &fileAccountIO{uci: newFakeUCI(nil).run}
	path := filepath.Join(root, accountJournalPath)
	nulls := `{"server_host":null,"mqtt_password":null,"mqtt_broker_url":null,"link_gateway_device_eui":null}`
	for raw, version := range map[string]int{
		`{"version":1,"operation_id":"a","marker":{"kind":"disconnect","username":"u"},"before":` + nulls + `,"after":` + nulls + `}`: 1,
		// request_username is absent when the flow had none.
		`{"version":1,"marker":{"kind":"link","username":"u","token":"t","context":{},"reply":{}},"before":` + nulls + `,"after":` + nulls + `}`: 1,
		`{"version":2,"marker":{"kind":"disconnect","username":"u"},"before":` + nulls + `,"after":` + nulls + `}`:                               0,
		`{"version":1,"marker":{"kind":"disconnect","username":"u"},"after":` + nulls + `}`:                                                      0,
		`{"version":1,"marker":{"kind":"disconnect","username":"u"},"before":{},"after":` + nulls + `}`:                                          0,
		`{"version":1,"marker":{"kind":"disconnect","username":"u"},"before":{"server_host":1},"after":` + nulls + `}`:                           0,
		`{"version":1,"marker":{"kind":"link","username":"u","token":"t","context":{}},"before":` + nulls + `,"after":` + nulls + `}`:            0,
		`{"version":1,"before":` + nulls + `,"after":` + nulls + `}`:                                                                             0,
	} {
		if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		j, err := f.loadJournal()
		if err != nil || j == nil || j.version != version {
			t.Fatalf("%s: %+v %v, want version %d", raw, j, err, version)
		}
	}
	if err := os.WriteFile(path, []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := f.loadJournal(); err == nil {
		t.Fatal("an unreadable receipt must fail")
	}
}

func TestFileAccountUCI(t *testing.T) {
	paRoot(t)
	u := newFakeUCI(map[string]string{"server_host": "cloud.invalid", "mqtt_password": "fixture\r"})
	f := &fileAccountIO{uci: u.run}
	c, err := f.readConfig()
	if err != nil || c != (accountMQTT{host: paText("cloud.invalid"), password: paText("fixture")}) {
		t.Fatalf("read %+v %v", c, err)
	}
	want := accountMQTT{paText(""), sql.NullString{}, paText("wss://cloud.invalid/mqtt"), paText(jwrTestGateway)}
	u.calls = nil
	if err := f.writeConfig(want); err != nil {
		t.Fatal(err)
	}
	wantCalls := []string{
		"-q revert osi-server.cloud.server_host", "-q revert osi-server.cloud.mqtt_password",
		"-q revert osi-server.cloud.mqtt_broker_url", "-q revert osi-server.cloud.link_gateway_device_eui",
		"set osi-server.cloud.server_host=", "-q delete osi-server.cloud.mqtt_password",
		"set osi-server.cloud.mqtt_broker_url=wss://cloud.invalid/mqtt", "set osi-server.cloud.link_gateway_device_eui=" + jwrTestGateway,
		"commit osi-server",
	}
	if strings.Join(u.calls, "|") != strings.Join(wantCalls, "|") {
		t.Fatalf("calls\n%q\nwant\n%q", u.calls, wantCalls)
	}
	if got, err := f.readConfig(); err != nil || got != want {
		t.Fatalf("readback %+v %v", got, err)
	}
	// Deleting an option that is already missing is not a failure.
	if err := f.writeConfig(want); err != nil {
		t.Fatal(err)
	}
	u.failOn = "get osi-server.cloud.mqtt_broker_url"
	if _, err := f.readConfig(); err == nil {
		t.Fatal("a failed read must abort")
	}
	u.failOn = "commit"
	if err := f.writeConfig(want); err == nil {
		t.Fatal("a failed commit must fail")
	}
	u.failOn = ""
	a := &accountChanges{io: f}
	if err := a.persist(want); err != nil {
		t.Fatal(err)
	}
}

func TestFileAccountRestartRequest(t *testing.T) {
	root := paRoot(t)
	f := &fileAccountIO{uci: newFakeUCI(nil).run}
	if f.restartQueued() || diagnosticRestartPending() {
		t.Fatal("nothing published yet")
	}
	a := &accountChanges{io: f, now: func() time.Time { return time.Unix(1767355200, 900e6) }}
	if err := a.publish(accountJournal{operation: "op1", kind: "link"}); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, accountRequestDir)
	if names := paFiles(t, dir); len(names) != 1 || names[0] != "account_link-6f7031.json" {
		t.Fatal("request files", names)
	}
	data, err := os.ReadFile(filepath.Join(dir, "account_link-6f7031.json"))
	if err != nil || string(data) != `{"reason":"account_link","delaySeconds":10,"requestedAtEpoch":1767355200}` {
		t.Fatalf("request %s %v", data, err)
	}
	for path, mode := range map[string]os.FileMode{dir: 0o700, filepath.Join(dir, "account_link-6f7031.json"): 0o600} {
		if info, err := os.Stat(path); err != nil || info.Mode().Perm() != mode {
			t.Fatalf("%s mode %v %v", path, info.Mode(), err)
		}
	}
	if !f.restartQueued() || !diagnosticRestartPending() {
		t.Fatal("a published request is pending")
	}
	if err := os.Remove(filepath.Join(dir, "account_link-6f7031.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "gateway_identity_change-x.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if f.restartQueued() {
		t.Fatal("only account requests count")
	}
}

func TestFileAccountPreflight(t *testing.T) {
	root := paRoot(t)
	u := newFakeUCI(nil)
	f := &fileAccountIO{uci: u.run, db: filepath.Join(root, "data/db/farming.db")}
	if err := f.preflight(); err != nil {
		t.Fatal(err)
	}
	if names := paFiles(t, filepath.Join(root, "data/db")); len(names) != 0 {
		t.Fatal("probe left behind", names)
	}
	u.failOn = "get"
	if f.preflight() == nil {
		t.Fatal("UCI must answer")
	}
	u.failOn = ""
	if err := os.RemoveAll(filepath.Join(root, "data/db")); err != nil {
		t.Fatal(err)
	}
	if f.preflight() == nil {
		t.Fatal("the journal directory must take a file")
	}
	if f.syncDatabase() == nil {
		t.Fatal("a missing database must fail")
	}
	if err := os.MkdirAll(filepath.Join(root, "data/db"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.db, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := f.syncDatabase(); err != nil {
		t.Fatal("a missing WAL is skipped", err)
	}
}

func TestAllowPrivateTargets(t *testing.T) {
	u := newFakeUCI(nil)
	for _, c := range []struct {
		urls, insecure, stored string
		want                   bool
	}{
		{"1", "", "", true}, {" TRUE ", "", "", true}, {"", "yes", "", true},
		{"no", "1", "", false}, {"", "", "yes", true}, {"", "", "0", false}, {"", "", "", false},
	} {
		t.Setenv("ALLOW_PRIVATE_SERVER_URLS", c.urls)
		t.Setenv("ALLOW_INSECURE_SERVER_URL", c.insecure)
		delete(u.committed, "osi-server.cloud.allow_private_target")
		if c.stored != "" {
			u.committed["osi-server.cloud.allow_private_target"] = c.stored
		}
		if got := allowPrivateTargets(u.run); got != c.want {
			t.Errorf("%+v = %v", c, got)
		}
	}
}

// execUCI runs a stand-in uci from a temporary PATH: arguments without a
// shell, the exit status of a command that ran, an error only when none ran.
func TestExecUCI(t *testing.T) {
	dir := t.TempDir()
	script := "#!/bin/sh\nif [ \"$1\" = \"-q\" ] && [ \"$2\" = \"get\" ]; then\n  [ \"$3\" = \"osi-server.cloud.server_host\" ] || exit 1\n  printf 'cloud.invalid\\n'\n  exit 0\nfi\nprintf '%s|' \"$@\"\nexit 3\n"
	if err := os.WriteFile(filepath.Join(dir, "uci"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	if out, status, err := execUCI("-q", "get", "osi-server.cloud.server_host"); out != "cloud.invalid\n" || status != 0 || err != nil {
		t.Fatalf("get %q %d %v", out, status, err)
	}
	if _, status, err := execUCI("-q", "get", "osi-server.cloud.mqtt_password"); status != 1 || err != nil {
		t.Fatalf("missing %d %v", status, err)
	}
	if out, status, err := execUCI("set", "osi-server.cloud.x=a b;c"); out != "set|osi-server.cloud.x=a b;c|" || status != 3 || err != nil {
		t.Fatalf("set %q %d %v", out, status, err)
	}
	t.Setenv("PATH", t.TempDir())
	if _, _, err := execUCI("commit", "osi-server"); err == nil {
		t.Fatal("a missing uci is an error")
	}
}
