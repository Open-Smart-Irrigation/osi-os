package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"

	"osi-edge/internal/httpbody"
)

// Only tests pass true. Exercise the actual body parser, route parameters,
// authentication, authorization and transaction over a disposable database.
func journalWriteRequest(t *testing.T, b *backend, method, path, token, body string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Authorization", token)
	r.Header.Set("Content-Type", "application/json")
	rt, p, _, bad := lookup(method, requestTargetPath(r))
	if rt == nil || bad != "" {
		t.Fatalf("unregistered Journal route %s %s", method, path)
	}
	parsed, err := httpbody.Parse(r)
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	b.serveJournalWrite(w, r, p, parsed, true)
	return w
}

// journalReads are the GET routes' handlers before the release gate is closed.
var journalReads = map[string]func(*backend, http.ResponseWriter, *http.Request, bool){
	"/api/journal/catalog":           (*backend).serveJournalCatalog,
	"/api/journal/entries":           (*backend).serveJournalEntries,
	"/api/journal/plots":             (*backend).serveJournalPlots,
	"/api/journal/plot-groups":       (*backend).serveJournalPlotGroups,
	"/api/journal/export.csv":        (*backend).serveJournalCSV,
	"/api/journal/export.json":       (*backend).serveJournalResearchJSON,
	"/api/journal/export.package":    (*backend).serveJournalResearchPackage,
	"/api/journal/export.adapt.json": (*backend).serveJournalADAPT,
}

// serveJournalRead is ServeHTTP for a Journal GET with the user surface open:
// the same routing and sign-in gate, then the route's own read. Only tests
// can open it.
func serveJournalRead(b *backend, w http.ResponseWriter, r *http.Request) {
	rt, _, _, bad := lookup(r.Method, requestTargetPath(r))
	if rt == nil || bad != "" || b.signInGate(r) != 0 {
		b.ServeHTTP(w, r)
		return
	}
	journalReads["/"+strings.Join(rt.segments, "/")](b, w, r, true)
}

// journalReadRequest is historyRequest with the user surface open.
func journalReadRequest(b *backend, method, target, authorization string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	r := httptest.NewRequest(method, target, nil)
	if authorization != "" {
		r.Header.Set("Authorization", authorization)
	}
	serveJournalRead(b, w, r)
	return w
}

// openJournal is a read handler with the user surface open, for routeBehindGate.
func openJournal(read func(*backend, http.ResponseWriter, *http.Request, bool)) handlerFunc {
	return func(b *backend, w http.ResponseWriter, r *http.Request, _ params, _ httpbody.Body) {
		read(b, w, r, true)
	}
}

func (b *backend) journalPrincipal(ctx context.Context, header string) (journalReadPrincipal, *journalReadProblem) {
	id, name, problem := journalBearer(header)
	if problem != nil {
		return journalReadPrincipal{}, problem
	}
	return b.journalAccount(ctx, id, name)
}

const journalDisabled = `{"error":"journal_module_disabled","message":"The field journal is not available in this release"}`

var journalWriteCases = []struct{ method, path string }{
	{"POST", "/api/journal/entries"},
	{"PUT", "/api/journal/entries/11111111-1111-4111-8111-111111111111"},
	{"POST", "/api/journal/entries/11111111-1111-4111-8111-111111111111/void"},
	{"POST", "/api/journal/custom-vocab"},
	{"PUT", "/api/journal/custom-vocab/11111111-1111-4111-8111-111111111111"},
	{"POST", "/api/journal/plots"},
	{"PUT", "/api/journal/plots/11111111-1111-4111-8111-111111111111"},
	{"POST", "/api/journal/plot-groups"},
	{"PUT", "/api/journal/plot-groups/11111111-1111-4111-8111-111111111111"},
}

func TestJournalWriteReleaseGate(t *testing.T) {
	b := newHistoryWorkspacesBackend(t, "1")
	t.Setenv("DEVICE_EUI", "")
	token := historySessionToken(t, 1, "farmer")
	// Linked, so any journal row change would also reach the outbox triggers.
	b.historyExec(t, `INSERT INTO sync_link_state(peer_node,linked,gateway_device_eui,updated_at)
		VALUES ('cloud',1,'0016C001F1000001','2026-01-01T00:00:00.000Z')`)
	tables := strings.Split(jwrDB(t, b, `SELECT group_concat(name, ',') FROM (SELECT name FROM sqlite_master
		WHERE type='table' AND (name IN ('sync_outbox','sync_history_dirty_keys') OR name LIKE 'journal%') ORDER BY name)`), ",")
	if len(tables) < 3 {
		t.Fatal("tables", tables)
	}
	counts := func() string {
		t.Helper()
		var out []string
		for _, table := range tables {
			out = append(out, table+"="+jwrDB(t, b, `SELECT CAST(count(*) AS TEXT) FROM "`+table+`"`))
		}
		return strings.Join(out, " ")
	}
	before := counts()
	for _, route := range journalWriteCases {
		path := route.path + "?userSurface=true"
		w := historyPreferenceRequest(b, route.method, path, token, "application/json", `{"userSurface":true}`)
		if w.Code != 404 || w.Body.String() != journalDisabled {
			t.Errorf("%s %s: %d %s", route.method, path, w.Code, w.Body)
		}
		if after := counts(); after != before {
			t.Errorf("%s %s wrote rows: %s, was %s", route.method, path, after, before)
		}
		w = historyPreferenceRequest(b, route.method, path, "", "application/json", "{}")
		if w.Code != 401 || !strings.Contains(w.Body.String(), `"error":"unauthorized"`) {
			t.Errorf("no token %s: %d %s", path, w.Code, w.Body)
		}
		if after := counts(); after != before {
			t.Errorf("no token %s %s wrote rows: %s, was %s", route.method, path, after, before)
		}
	}
}

// Every registered Journal route, GET included, answers the one release gate
// of 0.9's handleHttpRequest: after the bearer and the secret, before the
// gateway identity and any database read.
func TestJournalReleaseGateCoversEveryRoute(t *testing.T) {
	cases := slices.Clone(journalWriteCases)
	for path := range journalReads {
		cases = append(cases, struct{ method, path string }{"GET", path})
	}
	covered := map[*route]bool{}
	for _, c := range cases {
		rt, _, _, _ := lookup(c.method, c.path)
		if rt == nil {
			t.Fatalf("unregistered Journal route %s %s", c.method, c.path)
		}
		covered[rt] = true
	}
	registered := 0
	for i := range routes {
		if rt := &routes[i]; len(rt.segments) > 1 && rt.segments[0] == "api" && rt.segments[1] == "journal" {
			registered++
			if !covered[rt] {
				t.Errorf("no release-gate case for %s %v", rt.method, rt.segments)
			}
		}
	}
	if registered != 17 || len(covered) != 17 {
		t.Fatalf("%d Journal routes, %d covered, want 17", registered, len(covered))
	}

	b := newHistoryWorkspacesBackend(t, "1")
	t.Setenv("OSI_EDGE_DATA_ROOT", t.TempDir())
	t.Setenv("JWT_SECRET", "")
	t.Setenv("DEVICE_EUI", "")
	secret := os.Getenv("AUTH_TOKEN_SECRET")
	token := historySessionToken(t, 1, "farmer")
	const unauthorized = `{"error":"unauthorized","message":"Unauthorized","details":null}`
	const noSecret = `{"error":"auth_unavailable","message":"Journal authentication is unavailable","details":null}`
	for _, c := range cases {
		t.Run(c.method+strings.ReplaceAll(c.path, "/", "_"), func(t *testing.T) {
			t.Setenv("AUTH_TOKEN_SECRET", secret)
			t.Setenv("userSurface", "true")
			body := `{"userSurface":true}`
			if c.method == "GET" {
				body = ""
			}
			target := c.path + "?userSurface=true&user_surface=1"
			send := func(authorization string) *httptest.ResponseRecorder {
				r := httptest.NewRequest(c.method, target, strings.NewReader(body))
				r.Header.Set("Content-Type", "application/json")
				r.Header.Set("userSurface", "true")
				r.Header.Set("X-User-Surface", "true")
				if authorization != "" {
					r.Header.Set("Authorization", authorization)
				}
				w := httptest.NewRecorder()
				b.ServeHTTP(w, r)
				return w
			}
			checkJournalHTTP(t, send(token), 404, journalDisabled)
			checkJournalHTTP(t, send(""), 401, unauthorized)
			checkJournalHTTP(t, send("Bearer x.y"), 401, unauthorized)

			// The route handler alone, past the shared sign-in gate, has no
			// database: any read would panic.
			rt, p, _, _ := lookup(c.method, c.path)
			direct := func(authorization string) *httptest.ResponseRecorder {
				r := httptest.NewRequest(c.method, target, nil)
				r.Header.Set("Authorization", authorization)
				w := httptest.NewRecorder()
				rt.handler(&backend{}, w, r, p, httpbody.Body{})
				return w
			}
			checkJournalHTTP(t, direct(token), 404, journalDisabled)
			checkJournalHTTP(t, direct("Bearer x.y"), 401, unauthorized)

			t.Setenv("AUTH_TOKEN_SECRET", "")
			checkJournalHTTP(t, send(token), 503, noSecret)
			checkJournalHTTP(t, send(""), 401, unauthorized)
		})
	}
}

func TestJournalWriteAdmission(t *testing.T) {
	b := newHistoryWorkspacesBackend(t, "1", `UPDATE users SET role='viewer' WHERE id=1`)
	t.Setenv("DEVICE_EUI", "0016C001F1000001")
	t.Setenv("DEVICE_EUI_CONFIDENCE", "authoritative")
	token := historySessionToken(t, 1, "farmer")
	for _, route := range journalWriteCases {
		w := journalWriteRequest(t, b, route.method, route.path, token, "{}")
		if w.Code != 403 || !strings.Contains(w.Body.String(), "Viewers cannot modify journal data") {
			t.Errorf("%s %s: %d %s", route.method, route.path, w.Code, w.Body)
		}
	}
	b.historyExec(t, `UPDATE users SET role='researcher' WHERE id=1`)
	for _, c := range []struct {
		token, body string
		code        int
		key         string
	}{
		{"", "{}", 401, "unauthorized"},
		{token, `{"owner_user_uuid":"ignored"}`, 400, "identity_field_forbidden"},
		{token, `{"author_name":"ignored"}`, 400, "identity_field_forbidden"},
		{token, `{"gatewayDeviceEui":"ignored"}`, 400, "identity_field_forbidden"},
		{token, `{"body":"` + strings.Repeat("x", 256*1024) + `"}`, 413, "body_too_large"},
		{token, "[]", 400, "invalid_body"},
	} {
		w := journalWriteRequest(t, b, "POST", "/api/journal/entries", c.token, c.body)
		if w.Code != c.code || !strings.Contains(w.Body.String(), c.key) {
			t.Errorf("want %s: %d %s", c.key, w.Code, w.Body)
		}
	}
}

func TestJournalWriteRevokedPlotGrant(t *testing.T) {
	const id = "11111111-1111-4111-8111-111111111111"
	const path = "/api/journal/plots/" + id
	t.Setenv("DEVICE_EUI", "0016C001F1000001")
	t.Setenv("DEVICE_EUI_CONFIDENCE", "authoritative")
	b := newHistoryWorkspacesBackend(t, "1",
		`INSERT INTO users(id,username,password_hash,created_at,role,user_uuid) VALUES (2,'other','synthetic-unused','2026-01-01','researcher','owner-b-account')`,
		`INSERT INTO journal_plots(plot_uuid,plot_code,owner_user_uuid,gateway_device_eui,sync_version) VALUES ('`+id+`','FIELD','owner-b-account','0016C001F1000001',1)`,
		`INSERT INTO journal_plot_settings(plot_uuid,layout_code,updated_at,updated_by_principal_uuid,sync_version) VALUES ('`+id+`','open_field','2026-01-01','owner-b-account',1)`,
		`INSERT INTO user_plot_assignments(assignment_uuid,user_uuid,plot_uuid,created_at) VALUES('grant-1','owner-a-account','`+id+`','2026-01-01')`)
	token := historySessionToken(t, 1, "farmer")
	w := journalWriteRequest(t, b, "PUT", path, token, `{"base_sync_version":1,"plot_code":"FIELD","layout_code":"open_field","name":"Granted"}`)
	if w.Code != 200 {
		t.Fatalf("delegated update: %d %s", w.Code, w.Body)
	}
	// Populate the read cache, then revoke without notifying this backend.
	checkJournalHTTP(t, historyRequest(b, "GET", "/api/journal/plots", token), 404, journalDisabled)
	w = journalReadRequest(b, "GET", "/api/journal/plots", token)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "Granted") {
		t.Fatalf("plot readback: %d %s", w.Code, w.Body)
	}
	b.historyExec(t, `UPDATE user_plot_assignments SET deleted_at='2026-01-02' WHERE assignment_uuid='grant-1'`)
	w = journalWriteRequest(t, b, "PUT", path, token, `{"base_sync_version":2,"plot_code":"FIELD","layout_code":"open_field","name":"Revoked"}`)
	if w.Code != 404 || !strings.Contains(w.Body.String(), "plot not found") {
		t.Fatalf("revoked update: %d %s", w.Code, w.Body)
	}
	var name, owner, actor string
	var version, events int
	err := b.db.QueryRowContext(t.Context(), `SELECT p.name,p.owner_user_uuid,s.updated_by_principal_uuid,p.sync_version,
 (SELECT COUNT(*) FROM sync_outbox WHERE aggregate_type='JOURNAL_PLOT' AND aggregate_key=p.plot_uuid)
 FROM journal_plots p JOIN journal_plot_settings s USING(plot_uuid) WHERE p.plot_uuid=?`, id).
		Scan(&name, &owner, &actor, &version, &events)
	if err != nil || name != "Granted" || owner != "owner-b-account" || actor != "owner-a-account" || version != 2 || events != 1 {
		t.Fatalf("plot %q owner %q actor %q version %d events %d: %v", name, owner, actor, version, events, err)
	}
}

func TestJournalWritePlotMutationRollback(t *testing.T) {
	t.Setenv("DEVICE_EUI", jwoTestGateway)
	t.Setenv("DEVICE_EUI_CONFIDENCE", "authoritative")
	b := newHistoryWorkspacesBackend(t, "0", jwoTestCloudPrimary,
		`UPDATE users SET user_uuid='`+jwoTestOwner+`' WHERE id=1`)
	token := historySessionToken(t, 1, "farmer")
	const body = `{"plot_uuid":"` + jwoTestPlot + `","plot_code":"P1","layout_code":"open_field","base_sync_version":0}`
	b.historyExec(t, `CREATE TRIGGER reject_snapshot BEFORE INSERT ON journal_edge_mutations
 WHEN NEW.operation='PLOT_SNAPSHOT' BEGIN SELECT RAISE(ABORT,'synthetic queue failure'); END`)
	w := journalWriteRequest(t, b, "POST", "/api/journal/plots", token, body)
	if w.Code != 500 || !strings.Contains(w.Body.String(), "internal_error") {
		t.Fatalf("failed enqueue: %d %s", w.Code, w.Body)
	}
	jwoTestCounts(t, b, 0, 0)
	var written int
	if err := b.db.QueryRow(`SELECT (SELECT COUNT(*) FROM journal_plots WHERE plot_uuid=?)
 + (SELECT COUNT(*) FROM journal_plot_settings WHERE plot_uuid=?)`, jwoTestPlot, jwoTestPlot).Scan(&written); err != nil || written != 0 {
		t.Fatalf("plot rows after rollback: %d, %v", written, err)
	}
	b.historyExec(t, "DROP TRIGGER reject_snapshot")
	w = journalWriteRequest(t, b, "POST", "/api/journal/plots", token, body)
	if w.Code != 201 {
		t.Fatalf("retry: %d %s", w.Code, w.Body)
	}
	jwoTestCounts(t, b, 0, 1)
	reply := jwoTestParse(t, w.Body.String())
	m := jwoTestReadMutation(t, b, reply.Get("mutation_uuid").MustString())
	if m.operation != "PLOT_SNAPSHOT" || m.workspace != jwoTestWorkspace || m.resource != jwoTestPlot {
		t.Fatalf("unexpected mutation: %+v", m)
	}
}

func TestJournalWriteResourceReceipts(t *testing.T) {
	b, token := jwrTestBackend(t, "0", jwoTestCloudPrimary, `UPDATE users SET user_uuid='`+jwoTestOwner+`' WHERE id=1`)
	term := jwrVocabBody(jwrActivity, 0, `"kind":"activity","mappings":[{"scheme_uri":"urn:synthetic","scheme_version":"1","mapping_role":"concept","external_id":"x1"}]`)
	got := jwrSend(t, b, "POST", jwrVocab, token, term, 201)
	jwrWant(t, got, "null", "outbox_event_uuid")
	m := jwoTestReadMutation(t, b, got.Get("mutation_uuid").MustString())
	if m.operation != "CUSTOM_VOCAB_UPSERT" || m.base != 0 || m.resource != jwrActivity ||
		!strings.Contains(m.payload, `"term_code":"custom.`+jwrActivity+`"`) {
		t.Fatalf("unexpected vocabulary mutation: %+v", m)
	}
	// Even on a V2 workspace, groups still use the V1 outbox.
	jwrSend(t, b, "POST", jwrPlots, token, jwrPlotBody(jwrPlotA, 0, "A", ""), 201)
	group := jwrSend(t, b, "POST", jwrGroups, token, jwrGroupBody(0, false, jwrPlotA), 201)
	jwrWant(t, group, "undefined", "mutation_uuid")
	event := jwrDB(t, b, `SELECT event_uuid FROM sync_outbox WHERE aggregate_type='JOURNAL_PLOT_GROUP' AND aggregate_key=?`, jwrGroupA)
	if event == "" || group.Get("outbox_event_uuid").MustString() != event {
		t.Fatalf("group receipt: %s, stored %q", jwrJSON(t, group), event)
	}
	jwoTestCounts(t, b, 1, 2)
}

func TestJournalWriteSensorContext(t *testing.T) {
	e := jweTestEnv(t, "1")
	e.b.historyExec(t, `INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,gateway_device_eui,created_at,updated_at)
 VALUES('A840410000000001','Synthetic probe','DRAGINO_LSN50',1,11,'`+jweTestGateway+`','2026-01-01','2026-01-01')`)
	// The entry starts at 06:00 UTC. A later reading must not leak into the snapshot.
	e.b.historyExec(t, `INSERT INTO device_data(deveui,recorded_at,swt_1,ext_temperature_c) VALUES
 ('A840410000000001','2026-05-01T05:55:00.000Z',23.5,17.5),
 ('A840410000000001','2026-05-01T06:01:00.000Z',42,21)`)
	e.create(jweTestBody(jweTestEntry1, jweTestPlotA, "final", 0, "irrigation", "2026-05-01T08:00", jweTestDepth, ""))
	snapshot := jwoTestParse(t, e.one("SELECT context_json FROM journal_entries WHERE entry_uuid=?", jweTestEntry1))
	jwrWant(t, snapshot, "23.5", "channels", "swt_1", "value")
	jwrWant(t, snapshot, `"kPa"`, "channels", "swt_1", "unit")
	jwrWant(t, snapshot, "17.5", "channels", "temperature", "value")
	jwrWant(t, snapshot, `"ext_temperature_c"`, "channels", "temperature", "source_key")
}
