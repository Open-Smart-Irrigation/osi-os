package main

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"osi-edge/internal/auth"
	"osi-edge/internal/jsvalue"
)

const (
	importTestValve        = "A840410000000001"
	importHoldTestSensor   = "A840410000000002"
	importHoldTestManifest = `{"createdAt":"2026-12-20T10:00:00Z","installationUuid":%s,"gatewayEui":"0016C001F1000001","valveExceptions":[%s]}`
	importTestUUID         = `"11111111-1111-4111-8111-111111111111"`
	importTestIsolated     = `{"deviceEui":"A840410000000001","kind":"water_shut","recordedBy":"Example Person","recordedAt":"2026-12-20T09:00:00Z","approvedBy":"Example Lead"}`
	importTestBoss         = `INSERT INTO users(id,username,password_hash,created_at,role,user_uuid) VALUES(5,'boss','synthetic-unused','2026-01-01','admin','uuid-boss')`
	importTestIdentity     = `INSERT INTO installation_identity(singleton_id,installation_uuid,created_at,updated_at) VALUES(1,` + "'11111111-1111-4111-8111-111111111111'" + `,'2026-01-01','2026-01-01')`
)

// importRig is a held gateway on a private data root, with a ChirpStack
// database in WAL mode, the real clock files and a reboot double.
type importRig struct {
	*testing.T
	b       *backend
	root    string
	clock   *clockRig
	chirp   *sql.DB
	reboots *atomic.Int32
}

func newImportRig(t *testing.T, installation, exceptions string, statements ...string) *importRig {
	t.Helper()
	b := newHistoryWorkspacesBackend(t, "0", append([]string{importTestBoss}, statements...)...)
	r := &importRig{T: t, b: b, root: t.TempDir(), clock: newClockRig(t)}
	t.Setenv("OSI_EDGE_DATA_ROOT", r.root)
	r.reboots, _ = rebootRouteDouble(b)
	writeFixture(t, r.path(importHoldPath), nil)
	writeFixture(t, r.path(importStartedPath), fmt.Appendf(nil, importHoldTestManifest, installation, exceptions))
	r.chirp = importChirpStack(t, r.path(importChirpStackPath))
	if b.importHeld = importHoldPresent(); !b.importHeld {
		t.Fatal("the rig is not held")
	}
	return r
}

func importChirpStack(t *testing.T, path string) *sql.DB {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	for _, statement := range []string{
		"PRAGMA journal_mode=WAL",
		"CREATE TABLE device_profile(id text not null primary key, name varchar(100) not null)",
		"CREATE TABLE device(dev_eui blob not null primary key, device_profile_id text not null, name varchar(100) not null)",
		"CREATE TABLE device_queue_item(id text not null primary key, dev_eui blob not null, created_at datetime not null, f_port smallint not null)",
		"CREATE TABLE multicast_group_queue_item(id text not null primary key, created_at datetime not null, gateway_id blob not null, f_port smallint not null)",
		"INSERT INTO device_profile VALUES('p-strega','OSI STREGA Gen1'),('p-kiwi','OSI KIWI'),('p-custom','Own profile')",
		"INSERT INTO device VALUES(x'A840410000000002','p-kiwi','Soil sensor')",
	} {
		if _, err := db.Exec(statement); err != nil {
			t.Fatal(statement, err)
		}
	}
	return db
}

func (r *importRig) path(p string) string { return filepath.Join(r.root, p) }

func (r *importRig) token(id float64, name string) string { return historySessionToken(r.T, id, name) }

func (r *importRig) state() map[string]any {
	r.Helper()
	w := callPasswordStep(r.b, "GET", importRoute, r.token(1, "farmer"), "")
	if w.Code != 200 {
		r.Fatalf("GET = %d %s", w.Code, w.Body)
	}
	return r.decode(w)
}

func (r *importRig) decode(w *httptest.ResponseRecorder) map[string]any {
	r.Helper()
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		r.Fatal(err, w.Body)
	}
	return body
}

func (r *importRig) confirm(token string, retired bool, digest any) *httptest.ResponseRecorder {
	r.Helper()
	body, err := json.Marshal(map[string]any{"old_card_retired": retired, "digest": digest})
	if err != nil {
		r.Fatal(err)
	}
	return callPasswordStep(r.b, "POST", importConfirmRoute, token, string(body))
}

func (r *importRig) confirmFresh() *httptest.ResponseRecorder {
	r.Helper()
	return r.confirm(r.token(5, "boss"), true, r.state()["digest"])
}

// refused asserts a refusal that left the hold, the record and the reboot alone.
func (r *importRig) refused(w *httptest.ResponseRecorder, status int, reason string) {
	r.Helper()
	if w.Code != status || r.decode(w)["error"] != reason {
		r.Fatalf("answer = %d %s, want %d %s", w.Code, w.Body, status, reason)
	}
	if !importHoldPresent() {
		r.Fatal("a refusal removed the hold")
	}
	if entries, _ := filepath.Glob(r.path(importConfirmedPath) + "*"); len(entries) != 0 {
		r.Fatal("a refusal wrote", entries)
	}
	if r.b.rebootsScheduled.Load() != 0 {
		r.Fatal("a refusal scheduled a reboot")
	}
}

// confirmed asserts the whole success and returns the record.
func (r *importRig) confirmed(w *httptest.ResponseRecorder, clock string) map[string]any {
	r.Helper()
	if w.Code != 200 {
		r.Fatalf("confirmation = %d %s", w.Code, w.Body)
	}
	raw, err := os.ReadFile(r.path(importConfirmedPath))
	if err != nil {
		r.Fatal(err)
	}
	info, _ := os.Stat(r.path(importConfirmedPath))
	manifest, _ := os.ReadFile(r.path(importStartedPath))
	sum := sha256.Sum256(manifest)
	var record map[string]any
	if err := json.Unmarshal(raw, &record); err != nil {
		r.Fatal(err)
	}
	answer := r.decode(w)
	at, _ := record["confirmedAt"].(string)
	when, err := time.Parse("2006-01-02T15:04:05.000Z", at)
	want := map[string]any{"confirmedAt": at, "clock": clock, "confirmedBy": "uuid-boss", "manifestSha256": hex.EncodeToString(sum[:])}
	if err != nil || time.Since(when).Abs() > time.Minute || !reflect.DeepEqual(record, want) || info.Mode().Perm() != 0o600 ||
		!reflect.DeepEqual(answer, map[string]any{"confirmedAt": at, "clock": clock}) {
		r.Fatalf("record %s mode %v, answer %s, time %v", raw, info.Mode(), w.Body, err)
	}
	if left, _ := filepath.Glob(r.path(importConfirmedPath) + ".*"); len(left) != 0 {
		r.Fatal("temporary files left", left)
	}
	if importHoldPresent() || r.b.rebootsScheduled.Load() != 1 {
		r.Fatalf("held %t, reboots %d", importHoldPresent(), r.b.rebootsScheduled.Load())
	}
	return record
}

// importStdout returns what run prints to standard output.
func importStdout(t *testing.T, run func()) string {
	t.Helper()
	file, err := os.Create(filepath.Join(t.TempDir(), "stdout"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	saved := os.Stdout
	os.Stdout = file
	defer func() { os.Stdout = saved }()
	run()
	data, err := os.ReadFile(file.Name())
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestImportHoldPresentFailsClosed(t *testing.T) {
	root := t.TempDir()
	t.Setenv("OSI_EDGE_DATA_ROOT", root)
	if importHoldPresent() {
		t.Fatal("held without /etc")
	}
	writeFixture(t, filepath.Join(root, "etc"), nil) // a file: ENOTDIR
	if !importHoldPresent() {
		t.Fatal("ENOTDIR counted as absent")
	}
	if err := os.Remove(filepath.Join(root, "etc")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "etc"), 0o700); err != nil {
		t.Fatal(err)
	}
	if importHoldPresent() {
		t.Fatal("held without a file")
	}
	hold := filepath.Join(root, importHoldPath)
	if err := os.Symlink(hold, hold); err != nil { // ELOOP
		t.Fatal(err)
	}
	if !importHoldPresent() {
		t.Fatal("ELOOP counted as absent")
	}
}

// Row 17: what a held gateway serves.
func TestImportHeldHTTPGate(t *testing.T) {
	hash, err := auth.NewPasswordHash(jsvalue.Str("synthetic-pass"))
	if err != nil {
		t.Fatal(err)
	}
	r := newImportRig(t, importTestUUID, "", `INSERT INTO users(id,username,password_hash,created_at,role,user_uuid)
		VALUES(7,'signer','`+hash+`','2026-01-01','admin','uuid-signer')`)
	r.b.guiDir = t.TempDir()
	writeFixture(t, filepath.Join(r.b.guiDir, "index.html"), []byte("<html>gui</html>"))
	boss := r.token(5, "boss")
	dump := func() string {
		rows, err := queryZones(t.Context(), r.b.db, `SELECT (SELECT count(*) FROM users) u,(SELECT count(*) FROM valve_schedules) s,
			(SELECT count(*) FROM valve_actuation_expectations) e,(SELECT count(*) FROM applied_commands) a,(SELECT count(*) FROM actuator_log) l,
			(SELECT count(*) FROM irrigation_zones) z,(SELECT count(*) FROM sync_outbox) o,(SELECT count(*) FROM app_settings) k`)
		if err != nil {
			t.Fatal(err)
		}
		return valveJSON(rows[0])
	}
	before := dump()
	const held = `{"error":"import_held"}`
	for _, c := range []struct{ method, target string }{
		{"POST", "/auth/register"}, {"POST", "/AUTH/register/"}, {"POST", "/auth/login/x"}, {"POST", "//auth/login"},
		{"POST", "/api/valve/" + importTestValve}, {"POST", "/api/v1/valves/" + importTestValve + "/cancel"},
		{"PUT", "/api/valves/" + importTestValve + "/settings"}, {"POST", "/api/valves/" + importTestValve + "/schedules"},
		{"PUT", "/api/irrigation-zones/1/schedule"}, {"PUT", "/api/irrigation-zones/1/irrigation-policy"},
		{"POST", "/api/account-link"}, {"DELETE", "/api/account-link"}, {"POST", "/api/sync/force"},
		{"POST", "/api/system/reboot"}, {"POST", "/api/system/fan"}, {"PUT", "/api/system/settings"}, {"POST", "/api/users"},
		{"DELETE", "/api/devices/" + importTestValve}, {"PUT", importConfirmRoute}, {"POST", importRoute},
		{"POST", "/gui/"}, {"PATCH", "/api/me"}, {"OPTIONS", "/api/devices"}, {"POST", "/no/such/route"},
	} {
		// A refusal reads neither the token nor the body.
		for _, token := range []string{"", boss} {
			w := callPasswordStep(r.b, c.method, c.target, token, "{broken")
			if w.Code != 409 || w.Body.String() != held {
				t.Errorf("%s %s = %d %s", c.method, c.target, w.Code, w.Body)
			}
		}
	}
	if after := dump(); after != before {
		t.Fatalf("a refused request wrote: %s, before %s", after, before)
	}
	for _, c := range []struct {
		method, target, token, body string
		status                      int
	}{
		{"GET", "/gui/", "", "", 200}, {"GET", "/api/me", boss, "", 200}, {"HEAD", "/api/me", boss, "", 200},
		{"GET", "/api/me", "", "", 401}, {"GET", importRoute, "", "", 401}, {"GET", importRoute, r.token(1, "farmer"), "", 200},
		{"GET", systemFeaturesPath, "", "", 200},
		{"POST", "/auth/login", "", `{"username":"signer","password":"synthetic-pass"}`, 200},
		{"POST", "/auth/login/", "", `{"username":"signer","password":"wrong-pass"}`, 401},
	} {
		if w := callPasswordStep(r.b, c.method, c.target, c.token, c.body); w.Code != c.status {
			t.Errorf("%s %s = %d %.200s, want %d", c.method, c.target, w.Code, w.Body, c.status)
		}
	}
	// Control: the same requests reach their handlers without the hold.
	r.b.importHeld = false
	if w := callPasswordStep(r.b, "POST", "/auth/register", "", `{}`); w.Code != 400 {
		t.Fatalf("not held: register = %d %s", w.Code, w.Body)
	}
}

// Row 17: no linked-only request and no forecast request leaves.
func TestImportHeldSendsNoCloudRequest(t *testing.T) {
	t.Setenv("DEVICE_MQTT_PASSWORD", "synthetic")
	t.Setenv("OSI_EDGE_DATA_ROOT", t.TempDir())
	var hits atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server.Listener.Close()
	server.Listener = listener
	server.Start()
	defer server.Close()
	b := &backend{importHeld: true}
	b.wireCloud(filepath.Join(t.TempDir(), "farming.db"), x509.NewCertPool())
	send := func(path string) error {
		request, err := http.NewRequest("GET", server.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		response, err := b.cloudJobs.transport.RoundTrip(request)
		if err == nil {
			response.Body.Close()
		}
		return err
	}
	paths := []string{"/api/v1/sync/pending-commands", "/base/api/v1/sync/events", "/api/v2/journal/x", "/auth/refresh-sync"}
	for _, path := range paths {
		if err := send(path); !errors.Is(err, errAccountPending) {
			t.Errorf("%s: %v", path, err)
		}
	}
	if hits.Load() != 0 {
		t.Fatal(hits.Load(), "requests left a held gateway")
	}
	b.importHeld = false
	for _, path := range paths {
		if err := send(path); err != nil {
			t.Errorf("control %s: %v", path, err)
		}
	}
	if int(hits.Load()) != len(paths) {
		t.Fatal("control requests", hits.Load())
	}

	// The forecast transport dials nothing, whatever dialer it was built with.
	dials := 0
	transport := newWeatherTransport(nil, func(context.Context, string, string) (net.Conn, error) {
		dials++
		return nil, errors.New("synthetic")
	})
	b.forecastHTTP = &forecastRoundTripper{transport: transport}
	forecast := func() error {
		request, _ := http.NewRequest("GET", "https://api.open-meteo.com/v1/forecast", nil)
		_, err := b.forecastHTTP.RoundTrip(request)
		return err
	}
	if err := forecast(); err == nil || dials != 1 {
		t.Fatal("control dial", err, dials)
	}
	var sealed error
	if out := importStdout(t, func() { sealed = b.enterImportHold() }); out != "OSI_IMPORT HELD\n" || sealed != nil {
		t.Fatalf("stdout %q", out)
	}
	if err := forecast(); !errors.Is(err, errImportHeld) || dials != 1 {
		t.Fatal("held dial", err, dials)
	}
}

// heldTables are the route tables ServeHTTP reads. The test checks that the
// source declares no other.
func heldTables() map[string][]route {
	return map[string][]route{
		"routes": routes, "supportReadRoutes": supportReadRoutes, "rawCSVRoutes": rawCSVRoutes, "fieldTestCSVRoutes": fieldTestCSVRoutes,
		"todayLitersRoutes": todayLitersRoutes, "accountChangeRoutes": accountChangeRoutes, "recoveryRoutes": recoveryRoutes,
		"forceRoutes": forceRoutes, "supportFileRoutes": supportFileRoutes, "watermarkWriteRoutes": watermarkWriteRoutes,
		"chameleonRefreshRoutes": chameleonRefreshRoutes,
	}
}

// heldGetAllowed is every effect the source lets a GET or HEAD reach, with the
// routes that reach it and why none of them waters, sends or starts anything
// while the import is not confirmed. There is no entry for ChirpStack, MQTT or
// a reboot. An entry nothing reaches any more fails the test.
var heldGetAllowed = []struct {
	effects []string
	routes  []string // nil: any
	reason  string
}{
	{[]string{"file: os.WriteFile"}, nil, "authSecret creates the token secret file when there is none"},
	{[]string{"process: exec.Command", "file: os.OpenFile", "file: os.Remove"},
		[]string{"/api/sync/state", "/api/account-link/status", heldForecastRoute},
		"fields of the account record; the routes read its active flag and call loadJournal and restartQueued, which read files"},
	{[]string{"job: go statement in startStartupHealth"}, []string{"/api/system/stats"},
		"main starts the check once; the route reads its result"},
	{[]string{"network: RoundTrip in cloudGate.RoundTrip", "network: RoundTrip in forecastClient.request",
		"network: RoundTrip in forecastRoundTripper.RoundTrip", "network: RoundTrip in historyTransport.RoundTrip",
		"network: RoundTrip in weatherRoundTripper.RoundTrip", "network: http.Transport", "network: net.Dialer", "job: time.AfterFunc"},
		[]string{heldForecastRoute}, "forecastHTTP, which enterImportHold closed; AfterFunc is the request's own timeout"},
	{[]string{"sql: INSERT INTO zone_weather_cache", "sql: INSERT INTO zone_shared_environment"},
		[]string{heldForecastRoute}, "stores an answer of forecastHTTP, and there is none"},
	{[]string{"sql: INSERT INTO radio_store_identity", "sql: INSERT INTO radio_store_schema_ledger",
		"sql: INSERT OR IGNORE INTO radio_store_identity", "sql: UPDATE radio_store_identity SET state"},
		[]string{"/api/network/observations"}, "creates the empty capture file radio.db"},
	{[]string{"sql: UPDATE valve_settings SET conditional_control_json"},
		[]string{"/api/irrigation-zones/:id/irrigation-policy", "/api/irrigation-zones/:id/irrigation-policy/decisions"},
		"records that a valve's stored answers are complete; no outbox trigger watches the column"},
	{[]string{"sql: UPDATE valve_actuation_expectations SET transport_json"},
		[]string{"/api/valves/:deveui/schedules"}, "records how long a one-time opening that was already sent may still be confirmed"},
}

const heldForecastRoute = "/api/irrigation-zones/:zone_id/environment-summary"

// While an import is not confirmed importHoldAllows passes every GET and HEAD,
// so none of them may water, send or start anything. The first half reads the
// source of every route; the second asks every route of a held gateway.
func TestImportHeldGetRoutesNoSideEffects(t *testing.T) {
	scan := newWiringScan(productionGo(t))
	reads := map[string][]string{} // table: patterns of its GET and HEAD routes
	for name, table := range heldTables() {
		for _, rt := range table {
			if rt.method == http.MethodGet || rt.method == http.MethodHead {
				reads[name] = append(reads[name], "/"+strings.Join(rt.segments, "/"))
			}
		}
	}

	t.Run("source", func(t *testing.T) {
		used := map[string]bool{}
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			h := newHeldReach(scan, method)
			var registered, tables []string
			for _, found := range h.registrations() {
				names := found.patterns
				if found.table != "" {
					tables = append(tables, found.table)
					if names = nil; reads[found.table] != nil {
						names = []string{found.table}
					}
				} else if slices.Contains(found.methods, http.MethodGet) || slices.Contains(found.methods, http.MethodHead) {
					if len(found.methods) > 1 {
						t.Errorf("one register call for %v", found.methods)
					}
					registered = append(registered, names...)
				} else {
					names = nil
				}
				if names == nil {
					continue
				}
				for effect, chain := range h.effects(found.handler) {
					for _, name := range names {
						ok := false
						for i, allowed := range heldGetAllowed {
							if slices.Contains(allowed.effects, effect) && (allowed.routes == nil || slices.Contains(allowed.routes, name)) {
								ok = true
								used[fmt.Sprint(i, effect)] = true
								used[fmt.Sprint(i, name)] = true
							}
						}
						if !ok {
							t.Errorf("%s %s reaches %q: %s", method, name, effect, chain)
						}
					}
				}
			}
			for _, list := range [][]string{registered, reads["routes"], tables} {
				slices.Sort(list)
			}
			if !slices.Equal(registered, reads["routes"]) {
				t.Errorf("GET routes in the source %v, in the table %v", registered, reads["routes"])
			}
			want := slices.Sorted(maps.Keys(heldTables()))
			if want = slices.DeleteFunc(want, func(s string) bool { return s == "routes" }); !slices.Equal(tables, want) {
				t.Errorf("route tables in the source %v, in the test %v", tables, want)
			}
			t.Logf("%s: %d registered routes and %d in tables", method, len(registered), len(slices.Concat(slices.Collect(maps.Values(reads))...))-len(reads["routes"]))
		}
		for i, allowed := range heldGetAllowed {
			for _, key := range slices.Concat(allowed.effects, allowed.routes) {
				if !used[fmt.Sprint(i, key)] {
					t.Errorf("allowed but not reached: %s (%s)", key, allowed.reason)
				}
			}
		}
		// The conditions of heldGetFalse: these paths are for POST only.
		for path, want := range map[string]string{"/api/valves/" + importTestValve + "/plan/resend": "POST",
			"/api/irrigation-zones/1/irrigation-policy/pause": "POST", "/api/irrigation-zones/1/irrigation-policy/retry-valve": "POST"} {
			if rt, _, allow, _ := lookup("GET", path); rt != nil || allow != want {
				t.Errorf("GET %s: found %t, allowed %q", path, rt != nil, allow)
			}
		}
	})

	// The scan does find these effects on the routes that have them.
	t.Run("controls", func(t *testing.T) {
		h := newHeldReach(scan, http.MethodPost)
		found := map[string]bool{}
		for _, r := range h.registrations() {
			if slices.Contains(r.methods, http.MethodPost) {
				for effect := range h.effects(r.handler) {
					for _, pattern := range r.patterns {
						found[pattern+" "+effect] = true
					}
				}
			}
		}
		for _, want := range []string{
			"/api/valves/:deveui/schedules chirpstack: EnqueueDeviceQueueItemRequest",
			"/api/valves/:deveui/plan/resend chirpstack: EnqueueDeviceQueueItemRequest",
			"/api/v1/valves/:deveui/cancel chirpstack: FlushDeviceQueueRequest",
			"/api/irrigation-zones/:id/irrigation-policy/pause chirpstack: FlushDeviceQueueRequest",
			"/api/system/reboot process: reboot",
		} {
			if !found[want] {
				t.Errorf("not found: POST %s", want)
			}
		}
	})

	// The dispatch inventory lists the entry points of its own scan, which
	// ignores the method. Its GET entries are the handlers shared with a write.
	t.Run("inventory", func(t *testing.T) {
		raw, err := os.ReadFile("../../../contracts/dispatch-inventory.json")
		if err != nil {
			t.Fatal(err)
		}
		var inventory struct {
			Entries []struct {
				Entry struct {
					Name    string
					Aliases []string
				}
				Boundary string
			}
		}
		if err := json.Unmarshal(raw, &inventory); err != nil {
			t.Fatal(err)
		}
		all := slices.Concat(slices.Collect(maps.Values(reads))...)
		var listed []string
		for _, e := range inventory.Entries {
			for _, name := range append(e.Entry.Aliases, e.Entry.Name) {
				method, pattern, _ := strings.Cut(name, " ")
				if method != http.MethodGet && method != http.MethodHead {
					continue
				}
				listed = append(listed, pattern)
				if !slices.Contains(all, pattern) || !strings.HasPrefix(e.Boundary, "Shares ") {
					t.Errorf("%s: registered %t, boundary %q", name, slices.Contains(all, pattern), e.Boundary)
				}
			}
		}
		slices.Sort(listed)
		if want := []string{"/api/improvement-requests", "/api/improvement-requests/diagnostics-preview",
			"/api/irrigation-zones/:id/irrigation-policy", "/api/irrigation-zones/:id/irrigation-policy/decisions",
			"/api/valves/:deveui/schedules"}; !slices.Equal(listed, want) {
			t.Errorf("GET entries of the inventory: %v", listed)
		}
	})

	t.Run("requests", func(t *testing.T) { heldGetRequests(t, reads) })
}

// heldGetRequests asks every GET route, with GET and with HEAD, on a held
// gateway that has a valve, a schedule, a linked account and a location.
func heldGetRequests(t *testing.T, reads map[string][]string) {
	var contacts atomic.Int32
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			contacts.Add(1)
			conn.Close()
		}
	}()
	address := "http://" + listener.Addr().String()
	r := newImportRig(t, importTestUUID, "", importValveRow(importTestValve, "STREGA_VALVE"), importTestClears, importTestIdentity,
		`INSERT INTO irrigation_zones(id,name,user_id,created_at,updated_at,zone_uuid,gateway_device_eui,latitude,longitude,timezone)
			VALUES(1,'North',1,'2026-01-01','2026-01-01','11111111-1111-4111-8111-111111111112','0016C001F1000001',46.5,7,'UTC')`,
		`UPDATE devices SET irrigation_zone_id=1`,
		`UPDATE installation_identity SET current_gateway_device_eui='0016C001F1000001'`,
		`UPDATE users SET auth_mode='server',server_url='`+address+`',server_sync_token='synthetic',server_linked_at='2026-01-02' WHERE id=1`,
		`INSERT INTO sync_link_state(peer_node,linked,server_url,cloud_user_id,gateway_device_eui,installation_uuid,updated_at)
			VALUES('cloud',1,'`+address+`','42','0016C001F1000001','11111111-1111-4111-8111-111111111111','2026-01-02')`,
		`INSERT INTO irrigation_schedules(irrigation_zone_id,trigger_metric,threshold_kpa,enabled) VALUES(1,'SWT_1',40,1)`,
		`INSERT INTO valve_schedules(schedule_uuid,device_eui,duration_minutes,timezone,kind,weekdays_mask,start_time)
			VALUES('s1','`+importTestValve+`',5,'UTC','WEEKLY',1,'06:00')`)
	t.Setenv("CHIRPSTACK_API_URL", address)
	t.Setenv("CHIRPSTACK_API_KEY", "synthetic")
	cfEnv(t)
	for path, text := range map[string]string{statsTemperaturePath: "40000\n", "/proc/loadavg": "0.1 0.1 0.1 1/100 1\n",
		"/proc/meminfo": "MemTotal: 100 kB\nMemFree: 50 kB\nMemAvailable: 60 kB\n"} {
		writeFixture(t, r.path(path), []byte(text))
	}
	b := r.b
	b.wireCloud(filepath.Join(t.TempDir(), "farming.db"), x509.NewCertPool())
	wireStockRoutes(b)
	b.fieldTestCSV = true // off in stock; its GET is asked all the same
	dialed := 0
	transport := newWeatherTransport(nil, func(context.Context, string, string) (net.Conn, error) {
		dialed++
		return nil, errors.New("synthetic")
	})
	b.forecastHTTP = &forecastRoundTripper{transport: transport}
	importStdout(t, func() {
		if err := b.enterImportHold(); err != nil {
			t.Error(err)
		}
	})
	// Count what still asks the closed transport.
	var closed []error
	seal := transport.DialContext
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := seal(ctx, network, address)
		closed = append(closed, err)
		return conn, err
	}

	before := heldTablesDump(t, b)
	asked := 0
	values := strings.NewReplacer(":deveui", importTestValve, ":gatewayEui", "0016C001F1000001", ":zone_uuid", "11111111-1111-4111-8111-111111111112")
	param := regexp.MustCompile(`:\w+`)
	for _, table := range slices.Sorted(maps.Keys(reads)) {
		for _, pattern := range reads[table] {
			target := param.ReplaceAllString(values.Replace(pattern), "1") + "?field=swt_1&scope=allZones&from=2026-12-01&to=2026-12-02"
			for _, method := range []string{http.MethodGet, http.MethodHead} {
				closed = nil
				w := callPasswordStep(b, method, target, r.token(1, "farmer"), "")
				if w.Code == http.StatusConflict && strings.Contains(w.Body.String(), "import") {
					t.Errorf("%s %s: refused by the hold: %s", method, target, w.Body)
				}
				t.Logf("%s %s = %d, %d closed dials", method, pattern, w.Code, len(closed))
				want := 0
				if pattern == heldForecastRoute {
					want = 3 // current weather, forecast and the OSI Server bundle
				}
				if len(closed) != want {
					t.Errorf("%s %s asked the closed forecast transport %d times, want %d", method, pattern, len(closed), want)
				}
				for _, err := range closed {
					if !errors.Is(err, errImportHeld) {
						t.Errorf("%s %s: dial answered %v", method, pattern, err)
					}
				}
				asked++
			}
		}
	}
	if contacts.Load() != 0 || dialed != 0 || r.reboots.Load() != 0 || b.rebootsScheduled.Load() != 0 {
		t.Errorf("%d requests: ChirpStack or cloud contacts %d, dials %d, reboots %d", asked, contacts.Load(), dialed, r.reboots.Load())
	}
	for name, rows := range heldTablesDump(t, b) {
		if rows != before[name] {
			t.Errorf("table %s changed:\n%s\nwas\n%s", name, rows, before[name])
		}
	}
	// Controls: the listener counts, and an open dialer is asked.
	if conn, err := net.Dial("tcp", listener.Addr().String()); err != nil {
		t.Fatal(err)
	} else {
		conn.Read(make([]byte, 1)) // until the listener has counted it
		conn.Close()
	}
	if contacts.Load() != 1 {
		t.Fatal("the contact counter does not count")
	}
}

// heldTablesDump is the content of every table of the farm database.
func heldTablesDump(t *testing.T, b *backend) map[string]string {
	t.Helper()
	read := func(query string) (out []string) {
		rows, err := b.db.QueryContext(t.Context(), query)
		if err != nil {
			t.Fatal(query, err)
		}
		defer rows.Close()
		columns, err := rows.Columns()
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			row, into := make([]any, len(columns)), make([]any, len(columns))
			for i := range row {
				into[i] = &row[i]
			}
			if err := rows.Scan(into...); err != nil {
				t.Fatal(query, err)
			}
			out = append(out, fmt.Sprintf("%q", row))
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return out
	}
	dump := map[string]string{}
	for _, name := range read(`SELECT name FROM sqlite_master WHERE type='table' ORDER BY name`) {
		name = strings.Trim(name, `["]`)
		dump[name] = strings.Join(read(`SELECT * FROM "`+name+`"`), "\n")
	}
	return dump
}

// A forecast transport the hold cannot close stops the start: no OSI_IMPORT
// HELD line, and runActive returns the error.
func TestImportHoldNeedsForecastTransport(t *testing.T) {
	other := &http.Transport{}
	for name, rt := range map[string]http.RoundTripper{
		"none": nil, "another type": other, "typed nil": (*forecastRoundTripper)(nil), "without a transport": &forecastRoundTripper{},
		"wrapped": struct{ http.RoundTripper }{&forecastRoundTripper{transport: newWeatherTransport(nil, nil)}},
	} {
		b := &backend{importHeld: true, forecastHTTP: rt}
		var err error
		out := importStdout(t, func() { err = b.enterImportHold() })
		if err == nil || out != "" {
			t.Errorf("%s: error %v, stdout %q", name, err, out)
		}
	}
	if other.DialContext != nil {
		t.Error("the other transport was changed")
	}
	b := &backend{importHeld: true, forecastHTTP: &forecastRoundTripper{transport: newWeatherTransport(nil, nil)}}
	var err error
	if out := importStdout(t, func() { err = b.enterImportHold() }); err != nil || out != importLineHeld+"\n" {
		t.Errorf("control: error %v, stdout %q", err, out)
	}
	// runActive returns it before anything is served or started.
	source, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`if err := b\.enterImportHold\(\); err != nil \{\s+return err\s+\}`).Match(source) {
		t.Error("runActive does not return the error of enterImportHold")
	}
}

// Row 17 on the real runActive: a held start runs only the fan timer and dials
// neither the local broker, the cloud broker nor Agroscope; the same start
// without the hold runs others and dials all three.
func TestImportHeldRunActive(t *testing.T) {
	for _, held := range []bool{true, false} {
		t.Run(fmt.Sprintf("held=%t", held), func(t *testing.T) {
			farmBootInject(t)
			root, _ := farmBootFixture(t, false)
			if held {
				writeFixture(t, filepath.Join(root, importHoldPath), nil)
			}
			broker, err := url.Parse(crashLoopBroker(t, true))
			if err != nil {
				t.Fatal(err)
			}
			// No other test listens on 127.0.0.2, so no test program that
			// runs at the same time can take the port once it is free.
			free, err := net.Listen("tcp4", "127.0.0.2:0")
			if err != nil {
				t.Fatal(err)
			}
			address := free.Addr().String()
			free.Close()
			for key, value := range map[string]string{
				"OSI_EDGE_HTTP_ADDR": address, "OSI_EDGE_MQTT_URL": broker.String(),
				"OSI_CLOUD_BROKER_URL": "mqtt://" + broker.Host, "DEVICE_EUI": "0016C001F1000001", "DEVICE_MQTT_PASSWORD": "synthetic",
				"AGROSCOPE_FORWARD_ENABLED": "1", "AGROSCOPE_MQTT_HOST": broker.Hostname(), "AGROSCOPE_MQTT_PORT": broker.Port(),
			} {
				t.Setenv(key, value)
			}

			// Every timer records its name instead of working.
			var mu sync.Mutex
			ticks := map[string]int{}
			saved := map[string]*edgeTimer{}
			maps.Copy(saved, timers)
			t.Cleanup(func() { clear(timers); maps.Copy(timers, saved) })
			for name, timer := range saved {
				timers[name] = &edgeTimer{period: 50 * time.Millisecond, boot: 10 * time.Millisecond, next: timer.next,
					fn: func(*backend, context.Context) error {
						mu.Lock()
						defer mu.Unlock()
						ticks[name]++
						return nil
					}}
			}

			var dialers sync.Map
			ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
			defer cancel()
			var local, status int
			var body string
			out := importStdout(t, func() {
				stopped := make(chan error, 1)
				go func() {
					stopped <- runActive(ctx, func() error {
						dialers.Store(importDialer(), true)
						return nil
					})
				}()
				base := "http://" + address
				for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(20 * time.Millisecond) {
					response, err := http.Get(base + systemFeaturesPath)
					if err == nil {
						response.Body.Close()
						local = response.StatusCode
						break
					}
					select {
					case err := <-stopped:
						t.Errorf("runActive ended early: %v", err)
						return
					default:
					}
					if time.Now().After(deadline) {
						t.Error("no HTTP")
						break
					}
				}
				response, err := http.Post(base+"/auth/register", "application/json", strings.NewReader("{}"))
				if err == nil {
					data, _ := io.ReadAll(response.Body)
					response.Body.Close()
					status, body = response.StatusCode, string(data)
				}
				time.Sleep(700 * time.Millisecond)
				cancel()
				if err := <-stopped; err != nil {
					t.Errorf("runActive = %v", err)
				}
			})
			var dialed []string
			dialers.Range(func(k, _ any) bool { dialed = append(dialed, k.(string)); return true })
			slices.Sort(dialed)
			mu.Lock()
			names := slices.Sorted(maps.Keys(ticks))
			fan := ticks[importHeldTimer]
			mu.Unlock()
			if local != 200 {
				t.Fatal("GET", local)
			}
			if held {
				if out != "OSI_IMPORT HELD\n" || status != 409 || body != `{"error":"import_held"}` || len(dialed) != 0 ||
					!slices.Equal(names, []string{importHeldTimer}) || fan < 3 {
					t.Fatalf("held start: stdout %q, register %d %s, dialed %v, timers %v, fan ticks %d", out, status, body, dialed, names, fan)
				}
				return
			}
			if out != "" || status != 400 || !slices.Equal(dialed, []string{"agroscope", "cloud", "local"}) || len(names) < 10 {
				t.Fatalf("control start: stdout %q, register %d %s, dialed %v, timers %v", out, status, body, dialed, names)
			}
		})
	}
}

// The list and its digest.
func TestImportStateLists(t *testing.T) {
	r := newImportRig(t, importTestUUID, importTestIsolated,
		`INSERT INTO irrigation_zones(id,name,user_id,created_at,updated_at,zone_uuid) VALUES(1,'North',1,'2026-01-01','2026-01-01','zone-1')`,
		importValveRow(importTestValve, "STREGA_VALVE"),
		`UPDATE devices SET irrigation_zone_id=1 WHERE deveui='`+importTestValve+`'`,
		`INSERT INTO valve_schedules(schedule_uuid,device_eui,kind,weekdays_mask,start_time,duration_minutes,timezone,enabled) VALUES('w1','`+importTestValve+`','WEEKLY',3,'06:00',20,'UTC',0)`,
		`INSERT INTO valve_schedules(schedule_uuid,device_eui,kind,fire_at,duration_minutes,timezone,once_state) VALUES('o1','`+importTestValve+`','ONCE','2026-12-20T06:00:00.000Z',5,'UTC','CANCELLED')`,
		`INSERT INTO irrigation_schedules(irrigation_zone_id,trigger_metric,threshold_kpa,enabled) VALUES(1,'SWT_1',40,0)`,
		`INSERT INTO irrigation_policies(policy_uuid,zone_uuid,condition_json,timezone,enabled) VALUES('p1','zone-1','{}','UTC',0)`)
	state := r.state()
	keys := slices.Sorted(maps.Keys(state))
	if want := []string{"digest", "held", "neverLinked", "pendingOpenings", "queuedDownlinks", "queuedSchedulePushes", "schedules", "unsafeReasons", "valveExceptions"}; !slices.Equal(keys, want) {
		t.Fatal(keys)
	}
	var kinds []string
	for _, row := range state["schedules"].([]any) {
		entry := row.(map[string]any)
		if entry["enabled"] != (entry["kind"] == "once") || entry["zoneName"] != "North" {
			t.Fatal(entry)
		}
		kinds = append(kinds, entry["kind"].(string))
	}
	if !slices.Equal(kinds, []string{"conditional", "once", "trigger", "weekly"}) {
		t.Fatal(kinds)
	}
	digest, _ := state["digest"].(string)
	if state["held"] != true || state["neverLinked"] != false || !regexp.MustCompile("^[0-9a-f]{64}$").MatchString(digest) ||
		len(state["unsafeReasons"].([]any)) != 0 || len(state["valveExceptions"].([]any)) != 1 || len(state["queuedDownlinks"].([]any)) != 0 {
		t.Fatal(state)
	}
	if again := r.state()["digest"]; again != digest {
		t.Fatal("digest is not stable")
	}
	r.b.historyExec(t, "UPDATE valve_schedules SET duration_minutes=21 WHERE schedule_uuid='w1'")
	if r.state()["digest"] == digest {
		t.Fatal("digest did not change with the list")
	}

	// Not held: the same shape, empty, and nothing is read.
	r.b.importHeld = false
	free := r.state()
	for _, list := range []string{"schedules", "pendingOpenings", "queuedDownlinks", "queuedSchedulePushes", "valveExceptions"} {
		if rows, ok := free[list].([]any); !ok || len(rows) != 0 { // null reads as "not sent"
			t.Fatal(list, free[list])
		}
	}
	if free["held"] != false || !slices.Equal(slices.Sorted(maps.Keys(free)), keys) {
		t.Fatal(free)
	}
	r.b.importHeld = true
	// An unreadable queue is reported as unknown, never as empty.
	r.chirp.Close()
	if err := os.Remove(r.path(importChirpStackPath)); err != nil {
		t.Fatal(err)
	}
	if lost := r.state(); lost["queuedDownlinks"] != nil || !reflect.DeepEqual(lost["unsafeReasons"], []any{importInternalError}) {
		t.Fatal(lost)
	}
	r.clock.trusted()
	r.refused(r.confirmFresh(), 500, importInternalError)
}

// The page's fields on entries that wait: what the dashboard reads from each
// (importHoldService.ts).
func TestImportStatePageFields(t *testing.T) {
	r := newImportRig(t, importTestUUID, importTestIsolated,
		`INSERT INTO irrigation_zones(id,name,user_id,created_at,updated_at,zone_uuid) VALUES(1,'North',1,'2026-01-01','2026-01-01','zone-1')`,
		importValveRow(importTestValve, "STREGA_VALVE"),
		`UPDATE devices SET irrigation_zone_id=1,name='Valve A' WHERE deveui='`+importTestValve+`'`,
		`INSERT INTO valve_schedules(schedule_uuid,device_eui,kind,weekdays_mask,start_time,duration_minutes,timezone,label) VALUES('w1','`+importTestValve+`','WEEKLY',3,'06:00',20,'UTC','Morning')`,
		`INSERT INTO valve_schedules(schedule_uuid,device_eui,kind,fire_at,duration_minutes,timezone,once_state) VALUES('o1','`+importTestValve+`','ONCE','2026-12-20T06:00:00.000Z',5,'UTC','PENDING')`,
		`INSERT INTO valve_once_dispatch_intents(schedule_uuid,device_eui,command_id,state) VALUES('o1','`+importTestValve+`','c1','UNKNOWN')`,
		`INSERT INTO irrigation_occurrences(schedule_uuid,local_date,local_time,device_eui,due_at,command_id,state,requested_duration_minutes) VALUES('w1','2026-12-20','06:00','`+importTestValve+`','2026-12-20T06:00:00Z','c2','PENDING',15)`,
		`INSERT INTO valve_actuation_expectations(expectation_id,device_eui,command_id,commanded_at,commanded_duration_seconds,expected_close_at,volume_source,created_at,reconciliation_state)
			VALUES('e1','`+importTestValve+`','c3','2026-12-20',90,'2026-12-20','none','2026-12-20','OBSERVED_RUNNING')`,
		`INSERT INTO valve_schedule_pushes(push_id,device_eui,purpose,weekday,fport,payload_hex,queued_at) VALUES('x','`+importTestValve+`','WEEKDAY_PLAN',0,14,'00','2026-12-20 08:00:00')`,
		`INSERT INTO app_settings(key,value,updated_at) VALUES('valve_snapshot_pending:`+importTestValve+`','{}','2026-12-20 09:00:00')`)
	if _, err := r.chirp.Exec(`INSERT INTO device VALUES(x'A840410000000001','p-strega','Radio name');INSERT INTO device_queue_item VALUES('q1',x'A840410000000001','2026-12-20 06:00:00',14)`); err != nil {
		t.Fatal(err)
	}
	valve := func(fields map[string]any) any {
		fields["deviceEui"], fields["deviceName"] = importTestValve, "Valve A"
		return fields
	}
	zoned := func(fields map[string]any) any {
		fields["zoneName"] = "North"
		return valve(fields)
	}
	state := r.state()
	for list, want := range map[string][]any{
		"schedules": {
			zoned(map[string]any{"kind": "once", "id": "o1", "enabled": true, "onceState": "PENDING", "fireAt": "2026-12-20T06:00:00.000Z", "durationMinutes": 5.0, "timezone": "UTC"}),
			zoned(map[string]any{"kind": "weekly", "id": "w1", "enabled": true, "weekdaysMask": 3.0, "startTime": "06:00", "durationMinutes": 20.0, "timezone": "UTC", "label": "Morning"}),
		},
		"pendingOpenings": {
			zoned(map[string]any{"source": "expectation", "id": "e1", "state": "OBSERVED_RUNNING", "conditional": false, "at": "2026-12-20", "durationMinutes": 1.5}),
			zoned(map[string]any{"source": "occurrence", "id": "w1 2026-12-20 06:00", "state": "PENDING", "conditional": true, "at": "2026-12-20T06:00:00Z", "durationMinutes": 15.0}),
			zoned(map[string]any{"source": "once_intent", "id": "o1", "state": "UNKNOWN", "conditional": false, "at": "2026-12-20T06:00:00.000Z", "durationMinutes": 5.0}),
		},
		"queuedDownlinks": {valve(map[string]any{"id": "q1", "fPort": 14.0, "queuedAt": "2026-12-20 06:00:00"})},
		"queuedSchedulePushes": {
			valve(map[string]any{"id": "x", "purpose": "WEEKDAY_PLAN", "fPort": 14.0, "queuedAt": "2026-12-20 08:00:00"}),
			valve(map[string]any{"id": "valve_snapshot_pending:" + importTestValve, "purpose": "SNAPSHOT_PENDING", "queuedAt": "2026-12-20 09:00:00"}),
		},
		"valveExceptions": {valve(map[string]any{"kind": "water_shut", "recordedBy": "Example Person", "approvedBy": "Example Lead", "recordedAt": "2026-12-20T09:00:00Z"})},
	} {
		if got := state[list]; !reflect.DeepEqual(got, want) {
			t.Errorf("%s:\n%v\nwant\n%v", list, got, want)
		}
	}
	if !reflect.DeepEqual(state["unsafeReasons"], []any{"water_pending"}) {
		t.Error(state["unsafeReasons"])
	}
}

func importValveRow(eui, kind string) string {
	return `INSERT INTO devices(deveui,name,type_id,user_id,created_at,updated_at) VALUES('` + eui + `','Example valve','` + kind + `',1,'2026-01-01','2026-01-01')`
}

// Row 18.
func TestImportConfirmRefusals(t *testing.T) {
	r := newImportRig(t, importTestUUID, "",
		`INSERT INTO users(id,username,password_hash,created_at,role,user_uuid,disabled_at) VALUES(8,'gone','x','2026-01-01','admin','uuid-gone','2026-01-02')`)
	r.clock.trusted()
	boss, digest := r.token(5, "boss"), r.state()["digest"]
	for _, token := range []string{"", "Bearer x.y"} {
		if w := r.confirm(token, true, digest); w.Code != 401 || !importHoldPresent() {
			t.Fatal(w.Code, w.Body)
		}
	}
	r.refused(r.confirm(r.token(1, "farmer"), true, digest), 403, "Forbidden")
	if w := r.confirm(r.token(8, "gone"), true, digest); w.Code != 401 || !importHoldPresent() {
		t.Fatal("disabled admin", w.Code, w.Body)
	}
	r.refused(r.confirm(boss, false, digest), 409, "old_card_not_retired")
	r.refused(r.confirm(boss, false, "stale"), 409, "old_card_not_retired") // first in order
	for _, body := range []string{`{}`, `{"old_card_retired":"true","digest":"x"}`, `{"old_card_retired":1}`} {
		r.refused(callPasswordStep(r.b, "POST", importConfirmRoute, boss, body), 409, "old_card_not_retired")
	}
	for _, stale := range []any{strings.Repeat("0", 64), "", nil, 5} {
		w := r.confirm(boss, true, stale)
		r.refused(w, 409, "list_changed")
		body := r.decode(w)
		delete(body, "error")
		if !reflect.DeepEqual(body, r.state()) {
			t.Fatal("list_changed without the fresh list", body)
		}
	}
	// A changed list needs the new digest.
	r.b.historyExec(t, `INSERT INTO irrigation_zones(id,name,user_id,created_at,updated_at,zone_uuid) VALUES(1,'North',1,'2026-01-01','2026-01-01','zone-1')`)
	r.b.historyExec(t, `INSERT INTO irrigation_schedules(irrigation_zone_id,trigger_metric,threshold_kpa,enabled) VALUES(1,'SWT_1',40,0)`)
	r.refused(r.confirm(boss, true, digest), 409, "list_changed")

	// Not held: refused, and no file is touched.
	r.b.importHeld = false
	r.refused(r.confirm(boss, true, r.state()["digest"]), 409, "not_held")
	r.b.importHeld = true

	// Without manifest.started there is nothing to record.
	if err := os.Rename(r.path(importStartedPath), r.path(importManifestPath)); err != nil {
		t.Fatal(err)
	}
	r.refused(r.confirmFresh(), 500, importInternalError)
	if err := os.Rename(r.path(importManifestPath), r.path(importStartedPath)); err != nil {
		t.Fatal(err)
	}
	// A record that cannot be written keeps the hold.
	if err := os.Mkdir(r.path(importConfirmedPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if w := r.confirmFresh(); w.Code != 500 || !importHoldPresent() || r.b.rebootsScheduled.Load() != 0 {
		t.Fatal(w.Code, w.Body)
	}
	if err := os.Remove(r.path(importConfirmedPath)); err != nil {
		t.Fatal(err)
	}
	r.confirmed(r.confirmFresh(), "trusted")
}

const importTestClears = `INSERT INTO valve_schedule_pushes(push_id,device_eui,purpose,weekday,fport,payload_hex,state,ack_status,queued_at,acked_at)
 WITH RECURSIVE n(d) AS (SELECT 0 UNION ALL SELECT d+1 FROM n WHERE d<6)
 SELECT 'clear-'||d,'` + importTestValve + `','WEEKDAY_PLAN',d,14+d,replace(hex(zeroblob(24)),'00','FF'),'ACKED',0,'2026-12-20 08:00:00','2026-12-20T08:10:00.000Z' FROM n`

// Row 18 and row 5 of 12.2: unsafe watering refuses with a fresh digest.
func TestImportConfirmUnsafeWatering(t *testing.T) {
	valve := importValveRow(importTestValve, "STREGA_VALVE")
	zone := `INSERT INTO irrigation_zones(id,name,user_id,created_at,updated_at,zone_uuid) VALUES(1,'North',1,'2026-01-01','2026-01-01','zone-1')`
	expectation := func(state, closed string) string {
		return `INSERT INTO valve_actuation_expectations(expectation_id,device_eui,command_id,commanded_at,commanded_duration_seconds,expected_close_at,volume_source,created_at,reconciliation_state,observed_close_at)
			VALUES('e1','` + importTestValve + `','c1','2026-12-20',60,'2026-12-20','none','2026-12-20','` + state + `',` + closed + `)`
	}
	occurrence := func(state string) string {
		return `INSERT INTO irrigation_occurrences(schedule_uuid,local_date,local_time,device_eui,due_at,command_id,state) VALUES('s1','2026-12-20','06:00','` + importTestValve + `','2026-12-20T06:00:00Z','c1','` + state + `')`
	}
	intent := func(state string) string {
		return `INSERT INTO valve_once_dispatch_intents(schedule_uuid,device_eui,command_id,state) VALUES('s1','` + importTestValve + `','c1','` + state + `')`
	}
	schedule := func(columns, values string) string {
		return `INSERT INTO valve_schedules(schedule_uuid,device_eui,duration_minutes,timezone,` + columns + `) VALUES('s1','` + importTestValve + `',5,'UTC',` + values + `)`
	}
	const push = `UPDATE valve_schedule_pushes SET `
	queue := func(eui, profile string) string {
		return "INSERT OR IGNORE INTO device VALUES(x'" + eui + "','" + profile + "','Example');INSERT INTO device_queue_item VALUES('q1',x'" + eui + "','2026-12-20 06:00:00',14)"
	}
	const otherValve = "A840410000000009"
	exception := func(eui, kind, recordedBy, approvedBy string) string {
		return `{"deviceEui":"` + eui + `","kind":"` + kind + `","recordedBy":"` + recordedBy + `","recordedAt":"2026-12-20T09:00:00Z","approvedBy":` + approvedBy + `}`
	}
	uc512 := importValveRow("A840410000000003", "MILESIGHT_UC512")
	const chirpValve = "INSERT INTO device VALUES(x'" + otherValve + "','p-strega','Other')"
	const chirpRenamed = "INSERT INTO device VALUES(x'" + otherValve + "','p-custom','Other')"
	const uncleared = "DELETE FROM valve_schedule_pushes"
	for _, c := range []struct {
		name, farm, chirp, exceptions, want string
		profile                             string // the environment variable that names p-custom
	}{
		{name: "cleared valve"},
		{name: "expectation pending", farm: expectation("PENDING_OBSERVATION", "NULL"), want: "water_pending"},
		{name: "expectation running", farm: expectation("OBSERVED_RUNNING", "NULL"), want: "water_pending"},
		{name: "expectation complete", farm: expectation("OBSERVED_COMPLETE", "'2026-12-20'")},
		{name: "intent pending", farm: intent("PENDING"), want: "water_pending"},
		{name: "intent attempted", farm: intent("ATTEMPTED"), want: "water_pending"},
		{name: "intent unknown", farm: intent("UNKNOWN"), want: "water_pending"},
		{name: "intent sent", farm: intent("SENT")},
		{name: "occurrence pending", farm: occurrence("PENDING"), want: "water_pending"},
		{name: "occurrence claimed", farm: occurrence("CLAIMED"), want: "water_pending"},
		{name: "occurrence reserved", farm: occurrence("RESERVED"), want: "water_pending"},
		{name: "occurrence attempted", farm: occurrence("ATTEMPTED"), want: "water_pending"},
		{name: "occurrence unknown", farm: occurrence("UNKNOWN"), want: "water_pending"},
		{name: "occurrence sent without close", farm: occurrence("SENT") + ";\n" + expectation("STALE_NO_OBSERVATION", "NULL"), want: "water_pending"},
		{name: "occurrence sent and closed", farm: occurrence("SENT") + ";\n" + expectation("OBSERVED_COMPLETE", "'2026-12-20'")},
		{name: "occurrence expired", farm: occurrence("EXPIRED")},
		{name: "queued push", farm: `INSERT INTO valve_schedule_pushes(push_id,device_eui,purpose,fport,payload_hex) VALUES('x','` + importTestValve + `','CLOCK_SYNC',22,'00')`, want: "water_pending"},
		{name: "snapshot key", farm: `INSERT INTO app_settings(key,value) VALUES('valve_snapshot_pending:` + importTestValve + `','{}')`, want: "water_pending"},
		{name: "weekly enabled", farm: schedule("kind,weekdays_mask,start_time", "'WEEKLY',1,'06:00'"), want: "water_pending"},
		{name: "weekly enabled but deleted", farm: schedule("kind,weekdays_mask,start_time,deleted_at", "'WEEKLY',1,'06:00','2026-12-20'")},
		{name: "once pending and disabled", farm: schedule("kind,fire_at,once_state,enabled", "'ONCE','2026-12-20T06:00:00Z','PENDING',0"), want: "water_pending"},
		{name: "once fired", farm: schedule("kind,fire_at,once_state", "'ONCE','2026-12-20T06:00:00Z','FIRED'")},
		{name: "trigger enabled", farm: zone + ";\nINSERT INTO irrigation_schedules(irrigation_zone_id,trigger_metric,threshold_kpa) VALUES(1,'SWT_1',40)", want: "water_pending"},
		{name: "trigger enabled and deleted", farm: zone + ";\nINSERT INTO irrigation_schedules(irrigation_zone_id,trigger_metric,threshold_kpa,deleted_at) VALUES(1,'SWT_1',40,'2026-12-20')", want: "water_pending"},
		{name: "policy enabled", farm: "INSERT INTO irrigation_policies(policy_uuid,zone_uuid,condition_json,timezone) VALUES('p1','zone-1','{}','UTC')", want: "water_pending"},
		{name: "valve downlink", chirp: queue(importTestValve, "p-strega"), want: "water_pending"},
		{name: "valve downlink under another profile", chirp: queue(importTestValve, "p-custom"), want: "water_pending"},
		{name: "downlink of a valve the farm does not know", chirp: queue("A840410000000009", "p-strega"), want: "water_pending"},
		{name: "sensor downlink", chirp: queue(importHoldTestSensor, "p-kiwi")},
		{name: "valve only ChirpStack knows", chirp: "INSERT INTO device VALUES(x'A840410000000009','p-strega','Other')", want: "valve_uncertain"},
		{name: "negative ack", farm: push + "state='FAILED',ack_status=1,error='negative_ack' WHERE push_id='clear-3'", want: "valve_uncertain"},
		{name: "ambiguous ack", farm: push + "error='ack_ambiguous' WHERE push_id='clear-3'", want: "valve_uncertain"},
		{name: "unknown transport", farm: push + `transport_json='{"phase":"UNKNOWN"}' WHERE push_id='clear-3'`, want: "valve_uncertain"},
		{name: "not the empty plan", farm: push + "payload_hex='00'||substr(payload_hex,3) WHERE push_id='clear-3'", want: "valve_uncertain"},
		{name: "acked before queued", farm: push + "acked_at='2026-12-20T07:59:59.000Z' WHERE push_id='clear-3'", want: "valve_uncertain"},
		{name: "one weekday missing", farm: "DELETE FROM valve_schedule_pushes WHERE push_id='clear-6'", want: "valve_uncertain"},
		{name: "a newer plan row", farm: `INSERT INTO valve_schedule_pushes(push_id,device_eui,purpose,weekday,fport,payload_hex,state,error) VALUES('new','` + importTestValve + `','WEEKDAY_PLAN',3,17,'00','FAILED','stale_unconfirmed')`, want: "valve_uncertain"},
		{name: "Gen2 with Gen1 clears", farm: "INSERT INTO valve_settings(device_eui,strega_generation) VALUES('" + importTestValve + "','GEN2')", want: "valve_uncertain"},
		{name: "Gen2 cleared", farm: "INSERT INTO valve_settings(device_eui,strega_generation) VALUES('" + importTestValve + "','GEN2');\n" +
			`INSERT INTO valve_schedule_pushes(push_id,device_eui,purpose,fport,payload_hex,state,ack_status,queued_at,acked_at) VALUES('g2','` + importTestValve + `','DAYMASK_PLAN',25,'80','ACKED',1,'2026-12-20 08:00:00','2026-12-20T08:10:00.000Z')`},
		{name: "UC512 has no clear", farm: importValveRow("A840410000000003", "MILESIGHT_UC512"), want: "valve_uncertain"},
		{name: "uncertain with an approved exception", farm: "DELETE FROM valve_schedule_pushes", exceptions: importTestIsolated},
		{name: "exception not approved", farm: "DELETE FROM valve_schedule_pushes", exceptions: strings.Replace(importTestIsolated, "Example Lead", " ", 1), want: "exception_unapproved"},
		{name: "exception does not excuse a queue", exceptions: importTestIsolated, chirp: queue(importTestValve, "p-strega"), want: "water_pending"},

		{name: "renamed STREGA profile, queued", chirp: queue(otherValve, "p-custom"), profile: "CHIRPSTACK_PROFILE_STREGA", want: "water_pending"},
		{name: "renamed STREGA Gen2 profile, queued", chirp: queue(otherValve, "p-custom"), profile: "CHIRPSTACK_PROFILE_STREGA_GEN2", want: "water_pending"},
		{name: "renamed UC512 profile, queued", chirp: queue(otherValve, "p-custom"), profile: "CHIRPSTACK_PROFILE_UC512", want: "water_pending"},
		{name: "another device's profile, queued", chirp: queue(otherValve, "p-custom")},
		{name: "downlink of a device ChirpStack does not list", chirp: "INSERT INTO device_queue_item VALUES('q1',x'" + otherValve + "','2026-12-20 06:00:00',14)", want: "water_pending"},
		{name: "downlink under a missing profile", chirp: queue(otherValve, "p-gone"), want: "water_pending"},
		{name: "multicast downlink", chirp: "INSERT INTO multicast_group_queue_item VALUES('mc-1','2026-12-20 10:00:00',x'0016C001F1000001',10)", want: "water_pending"},
		{name: "valve only ChirpStack knows, renamed profile", chirp: chirpRenamed, profile: "CHIRPSTACK_PROFILE_STREGA", want: "valve_uncertain"},
		{name: "valve only ChirpStack knows, approved exception", chirp: chirpValve, exceptions: exception(otherValve, "water_shut", "Example Person", `"Example Lead"`)},
		{name: "valve only ChirpStack knows, exception for another valve", chirp: chirpValve, exceptions: importTestIsolated, want: "valve_uncertain"},
		{name: "UC512, approved exception", farm: uc512, exceptions: exception("A840410000000003", "water_shut", "Example Person", `"Example Lead"`)},
		{name: "Gen2 without an answer", farm: uncleared + ";\nINSERT INTO valve_settings(device_eui,strega_generation) VALUES('" + importTestValve + "','GEN2')", want: "valve_uncertain"},
		{name: "Gen1 without an answer", farm: uncleared, want: "valve_uncertain"},
		{name: "a weekday plan without a weekday", farm: `INSERT INTO valve_schedule_pushes(push_id,device_eui,purpose,fport,payload_hex,state,error) VALUES('new','` + importTestValve + `','WEEKDAY_PLAN',17,'00','FAILED','stale_unconfirmed')`, want: "valve_uncertain"},
		{name: "exception with an empty approval", farm: uncleared, exceptions: exception(importTestValve, "water_shut", "Example Person", `""`), want: "exception_unapproved"},
		{name: "exception with a null approval", farm: uncleared, exceptions: exception(importTestValve, "water_shut", "Example Person", "null"), want: "exception_unapproved"},
		{name: "exception nobody recorded", farm: uncleared, exceptions: exception(importTestValve, "water_shut", "", `"Example Lead"`), want: "exception_unapproved"},
		{name: "exception of another kind", farm: uncleared, exceptions: exception(importTestValve, "valve_removed", "Example Person", `"Example Lead"`), want: "exception_unapproved"},
		{name: "unapproved exception for a cleared valve", exceptions: exception(importTestValve, "water_shut", "Example Person", `""`), want: "exception_unapproved"},
		{name: "a deleted valve without an answer", farm: uncleared + ";\nUPDATE devices SET deleted_at='2026-12-20'", want: "valve_uncertain"},
	} {
		t.Run(c.name, func(t *testing.T) {
			for _, name := range []string{"CHIRPSTACK_PROFILE_STREGA", "CHIRPSTACK_PROFILE_STREGA_GEN2", "CHIRPSTACK_PROFILE_UC512"} {
				t.Setenv(name, map[bool]string{true: "p-custom"}[name == c.profile])
			}
			r := newImportRig(t, importTestUUID, c.exceptions, valve, importTestClears)
			if c.farm != "" {
				historyRun(t, r.b, c.farm)
			}
			if c.chirp != "" {
				if _, err := r.chirp.Exec(c.chirp); err != nil {
					t.Fatal(err)
				}
			}
			r.clock.trusted()
			state := r.state()
			reasons := state["unsafeReasons"].([]any)
			w := r.confirmFresh()
			if c.want == "" {
				if len(reasons) != 0 {
					t.Fatal("the page names reasons", reasons)
				}
				r.confirmed(w, "trusted")
				return
			}
			r.refused(w, 409, c.want)
			// The page names the same reason, and shows what waits.
			if !slices.Contains(reasons, any(c.want)) {
				t.Fatal("the page names only", reasons)
			}
			shown := 0
			for _, list := range []string{"schedules", "pendingOpenings", "queuedDownlinks", "queuedSchedulePushes"} {
				rows, ok := state[list].([]any)
				if !ok {
					t.Fatal("the page has no", list, state)
				}
				shown += len(rows)
			}
			if c.want == "water_pending" && shown == 0 {
				t.Fatal("the page shows nothing that waits", state)
			}
		})
	}
}

// A ChirpStack database that cannot be read refuses with internal_error: the
// queue is unknown, not empty. The farm's own lists are still shown.
func TestImportConfirmChirpStackUnreadable(t *testing.T) {
	remove := func(t *testing.T, path string) {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	for name, spoil := range map[string]func(t *testing.T, path string){
		"readable":       nil,
		"missing":        remove,
		"not a database": func(t *testing.T, path string) { writeFixture(t, path, []byte(strings.Repeat("not a database ", 500))) },
		"empty file":     func(t *testing.T, path string) { writeFixture(t, path, nil) },
		"a directory": func(t *testing.T, path string) {
			remove(t, path)
			if err := os.Mkdir(path, 0o700); err != nil {
				t.Fatal(err)
			}
		},
		"no queue table":     func(t *testing.T, path string) { importExec(t, path, "DROP TABLE device_queue_item") },
		"no multicast table": func(t *testing.T, path string) { importExec(t, path, "DROP TABLE multicast_group_queue_item") },
		"no profile table":   func(t *testing.T, path string) { importExec(t, path, "DROP TABLE device_profile") },
	} {
		t.Run(name, func(t *testing.T) {
			// The gateway would confirm but for ChirpStack; the exception is listed.
			r := newImportRig(t, importTestUUID, importTestIsolated, importValveRow(importTestValve, "STREGA_VALVE"))
			r.clock.trusted()
			if spoil == nil {
				r.confirmed(r.confirmFresh(), "trusted")
				return
			}
			path := r.path(importChirpStackPath)
			if err := r.chirp.Close(); err != nil { // checkpoints and removes the WAL
				t.Fatal(err)
			}
			spoil(t, path)
			state := r.state()
			if !reflect.DeepEqual(state["unsafeReasons"], []any{importInternalError}) || state["queuedDownlinks"] != nil {
				t.Fatal(state["unsafeReasons"], state["queuedDownlinks"])
			}
			if len(state["valveExceptions"].([]any)) != 1 {
				t.Fatal("the farm's lists are not shown", state)
			}
			r.refused(r.confirmFresh(), 500, importInternalError)
		})
	}
}

// Row 19, on the marker files that the NTP hook writes.
func TestImportConfirmClock(t *testing.T) {
	for _, c := range []struct {
		name, installation string
		statements         []string
	}{
		{"linked", importTestUUID, []string{importTestIdentity, "INSERT INTO sync_link_state(peer_node,linked,updated_at) VALUES('cloud',1,'2026-01-01')"}},
		{"once linked", importTestUUID, []string{importTestIdentity, "INSERT INTO sync_link_state(peer_node,linked,updated_at) VALUES('cloud',0,'2026-01-01')"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newImportRig(t, c.installation, "", c.statements...)
			if r.b.testHooks {
				t.Fatal("the test hook always reports a trusted clock")
			}
			r.refused(r.confirmFresh(), 409, "clock_untrusted") // no marker
			r.clock.trusted()
			r.clock.write(r.clock.paths.boot, "boot-b\n") // the marker is from the earlier boot
			r.refused(r.confirmFresh(), 409, "clock_untrusted")
			r.clock.write(r.clock.paths.boot, "boot-a\n")
			r.clock.jumped() // the same stratum, 540 s off
			r.refused(r.confirmFresh(), 409, "clock_untrusted")
			// A rejected marker stays rejected (checkMarkerClock would not know).
			if primary, _ := r.clock.files(); primary == "" {
				t.Fatal("no rejection record: the runtime clock was not asked")
			}
			// The reboot: a new boot ID, a new marker, still held.
			r.clock.restart()
			r.clock.write(r.clock.paths.boot, "boot-c\n")
			r.clock.write(r.clock.paths.marker, fmt.Sprintf(`{"boot_id":"boot-c","epoch_ms":%d,"uptime_ms":%d,"stratum":2}`, time.Now().UnixMilli()-60_000, r.clock.uptime-60_000))
			r.confirmed(r.confirmFresh(), "trusted")
		})
	}
	t.Run("proven never linked, without a marker", func(t *testing.T) {
		r := newImportRig(t, "null", "", "INSERT INTO sync_link_state(peer_node,linked,updated_at) VALUES('cloud',0,'2026-01-01')",
			`INSERT INTO applied_commands(command_id,device_eui,command_type,applied_at,result,originator) VALUES('22222222-2222-4222-8222-222222222222','x','CLOSE','2026-01-01','APPLIED','edge')`)
		if r.state()["neverLinked"] != true {
			t.Fatal(r.state())
		}
		r.confirmed(r.confirmFresh(), "never_linked")
	})
	// null in the manifest is not a proof on its own, and neither is the farm.
	traces := map[string]string{
		"identity row":     importTestIdentity,
		"link state":       "INSERT INTO sync_link_state(peer_node,linked,updated_at,gateway_device_eui) VALUES('cloud',0,'2026-01-01','0016C001F1000001')",
		"linked flag":      "INSERT INTO sync_link_state(peer_node,linked,updated_at) VALUES('cloud',1,'2026-01-01')",
		"server_linked_at": "UPDATE users SET server_linked_at='2026-01-01' WHERE id=1",
		"auth_mode":        "UPDATE users SET auth_mode='server' WHERE id=1",
		"cloud command":    "INSERT INTO applied_commands(command_id,device_eui,command_type,applied_at,result,originator) VALUES('41','x','CLOSE','2026-01-01','APPLIED','uuid-boss')",
		"cloud originator": "INSERT INTO applied_commands(command_id,device_eui,command_type,applied_at,result,originator) VALUES('c-41','x','CLOSE','2026-01-01','APPLIED','cloud')",
		"cloud ack":        "INSERT INTO command_ack_outbox(command_id,payload_json,created_at) VALUES('41','{}','2026-01-01')",
		"delivered event":  "INSERT INTO sync_outbox(event_uuid,aggregate_type,aggregate_key,op,payload_json,occurred_at,delivered_at) VALUES('e','ZONE','k','UPSERT','{}','2026-01-01','2026-01-01')",
	}
	for _, name := range slices.Sorted(maps.Keys(traces)) {
		t.Run("once linked without identity: "+name, func(t *testing.T) {
			r := newImportRig(t, "null", "", traces[name])
			if r.state()["neverLinked"] != false {
				t.Fatal("counted as never linked")
			}
			r.refused(r.confirmFresh(), 409, "clock_untrusted")
		})
	}
	for name, manifest := range map[string]string{
		"a UUID": fmt.Sprintf(importHoldTestManifest, importTestUUID, ""), "no UUID field": `{"valveExceptions":[]}`, "not JSON": `{"installationUuid":null`,
	} {
		t.Run("manifest with "+name, func(t *testing.T) {
			r := newImportRig(t, "null", "")
			writeFixture(t, r.path(importStartedPath), []byte(manifest))
			r.refused(r.confirmFresh(), 409, "clock_untrusted")
		})
	}
	t.Run("no manifest", func(t *testing.T) {
		r := newImportRig(t, "null", "")
		if err := os.Remove(r.path(importStartedPath)); err != nil {
			t.Fatal(err)
		}
		r.refused(r.confirmFresh(), 409, "clock_untrusted")
	})
}

// Cuts d and e of 12.1.
func TestImportConfirmPowerCuts(t *testing.T) {
	// The record is private by its own mode, not by the umask.
	mask := syscall.Umask(0)
	t.Cleanup(func() { syscall.Umask(mask) })
	r := newImportRig(t, importTestUUID, "")
	r.clock.trusted()
	// Cut d: the record is there, the hold too. A start comes back held.
	if err := writeImportConfirmation([]byte(`{"confirmedAt":"2026-12-20T10:00:00.000Z"}`)); err != nil {
		t.Fatal(err)
	}
	if r.b.importHeld = importHoldPresent(); !r.b.importHeld {
		t.Fatal("cut d: not held")
	}
	if w := callPasswordStep(r.b, "POST", "/api/system/reboot", r.token(5, "boss"), ""); w.Code != 409 {
		t.Fatal("cut d: open", w.Code)
	}
	var w *httptest.ResponseRecorder
	digest := r.state()["digest"]
	if out := importStdout(t, func() { w = r.confirm(r.token(5, "boss"), true, digest) }); out != "OSI_IMPORT CONFIRMED\n" {
		t.Fatalf("stdout %q", out)
	}
	record := r.confirmed(w, "trusted")
	// Until the reboot the process stays held; a repeat changes nothing.
	if w := r.confirm(r.token(5, "boss"), true, digest); w.Code != 409 || r.decode(w)["error"] != "not_held" {
		t.Fatal(w.Code, w.Body)
	}
	if w := callPasswordStep(r.b, "POST", "/auth/register", "", "{}"); w.Code != 409 {
		t.Fatal("open before the reboot", w.Code)
	}
	// Cut e: the hold is gone. A start is not held and keeps the stored time.
	if r.b.importHeld = importHoldPresent(); r.b.importHeld {
		t.Fatal("cut e: held")
	}
	raw, err := os.ReadFile(r.path(importConfirmedPath))
	if err != nil || !strings.Contains(string(raw), record["confirmedAt"].(string)) || r.b.rebootsScheduled.Load() != 1 {
		t.Fatal(err, string(raw), r.b.rebootsScheduled.Load())
	}
}

func TestImportConfirmMulticastQueueRefused(t *testing.T) {
	r := newImportRig(t, "null", "")
	if _, err := r.chirp.Exec(`INSERT INTO multicast_group_queue_item VALUES('mc-1','2026-12-20 10:00:00',x'0016C001F1000001',10)`); err != nil {
		t.Fatal(err)
	}
	r.refused(r.confirmFresh(), 409, "water_pending")
	if !importHoldPresent() {
		t.Fatal("hold removed despite queued multicast downlink")
	}
}

// importDialer names the client that asked runActive's dial guard.
func importDialer() string {
	stack := make([]byte, 16<<10)
	stack = stack[:runtime.Stack(stack, false)]
	switch text := string(stack); {
	case strings.Contains(text, "cloudDialGate"):
		return "cloud"
	case strings.Contains(text, "agroscope"), strings.Contains(text, "Agroscope"):
		return "agroscope"
	case strings.Contains(text, "internal/ingest"):
		return "local"
	default:
		return "unknown: " + text
	}
}
