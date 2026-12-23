package main

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"osi-edge/internal/jsvalue"
)

const (
	aaUsers   = "/api/users"
	aaSelf    = aaUsers + "/" + grantAdmin
	aaOther   = aaUsers + "/" + grantUser
	aaCreate  = `{"username":"  seedling ","password":"synthetic-only"}`
	aaRole    = `{"role":" VIEWER "}`
	aaDisable = `{"disabled":true}`
	aaEnable  = `{"disabled":false}`
	aaReset   = `{"temporary_password":"synthetic-replacement"}`
)

// Reuse the disposable accounts and in-process HTTP client from the grants tests.
func aaFixture(t *testing.T) grantFixture {
	t.Helper()
	b, admin := jwrTestBackend(t, "1", jwrCollaborator,
		"UPDATE users SET role='admin',user_uuid='"+grantAdmin+"' WHERE id=1",
		"UPDATE users SET user_uuid='"+grantUser+"' WHERE id=2",
		"UPDATE scoped_access_emit SET enabled=1 WHERE id=1")
	return grantFixture{b: b, admin: admin, collab: historySessionToken(t, 2, "collab")}
}

func aaListRow(t *testing.T, g grantFixture, id string) jsvalue.Value {
	t.Helper()
	users := g.request(t, "GET", aaUsers, g.admin, "", 200).Get("users")
	for _, row := range users.List {
		if row.Get("user_uuid").MustString() == id {
			if row.Get("password_hash").Kind != jsvalue.Undefined {
				t.Fatal("credential in user list")
			}
			return row
		}
	}
	t.Fatal("missing user")
	return jsvalue.Value{}
}

func aaEvents(t *testing.T, g grantFixture, id, want string) {
	t.Helper()
	got := jwrDB(t, g.b, `SELECT coalesce(group_concat(summary,','),'') FROM (
 SELECT sync_version||'/'||json_extract(payload_json,'$.role')||'/'||
 (json_type(payload_json,'$.disabled_at')='text') AS summary FROM sync_outbox
 WHERE aggregate_type='USER' AND aggregate_key=? ORDER BY sync_version)`, id)
	if got != want {
		t.Fatalf("user events %q want %q", got, want)
	}
	if bad := jwrDB(t, g.b, `SELECT count(*) FROM sync_outbox WHERE aggregate_key=? AND
 (op!='USER_UPSERTED' OR json_extract(payload_json,'$.user_uuid') IS NOT aggregate_key
 OR json_extract(payload_json,'$.sync_version') IS NOT sync_version
 OR payload_json LIKE '%password%' OR payload_json LIKE '%synthetic-%')`, id); bad != "0" {
		t.Fatal("invalid user event")
	}
}

func TestAdminAccountLifecycle(t *testing.T) {
	g := aaFixture(t)
	created := g.request(t, "POST", aaUsers, g.admin, aaCreate, 201)
	id := created.Get("user_uuid").MustString()
	if !regexp.MustCompile("^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$").MatchString(id) {
		t.Fatal("expected UUID v4")
	}
	jwrWant(t, created, `"seedling"`, "username")
	jwrWant(t, created, `"researcher"`, "role")
	jwrWant(t, created, `"local"`, "auth_mode")
	if jwrJSON(t, aaListRow(t, g, id)) != jwrJSON(t, created) {
		t.Fatal("list disagrees with create")
	}
	if got := jwrDB(t, g.b, "SELECT edge_originated||'/'||sync_version FROM users WHERE user_uuid=?", id); got != "1/1" {
		t.Fatal(got)
	}
	g.request(t, "POST", aaUsers, g.admin, aaCreate, 409)
	login := func(status int) jsvalue.Value {
		t.Helper()
		return g.request(t, "POST", "/auth/login", "", `{"username":"seedling","password":"synthetic-only"}`, status)
	}
	token := "Bearer " + login(200).Get("token").MustString()
	me := func(status int) jsvalue.Value { t.Helper(); return g.request(t, "GET", "/api/me", token, "", status) }
	jwrWant(t, me(200), `"researcher"`, "role")
	path := aaUsers + "/" + id
	// Each account write sets users.updated_at, which ends sessions issued
	// before it (#876). The pause keeps the write in a later millisecond.
	time.Sleep(5 * time.Millisecond)
	jwrWant(t, g.request(t, "PUT", path+"/role", g.admin, aaRole, 200), `"viewer"`, "role")
	me(401)
	token = "Bearer " + login(200).Get("token").MustString()
	jwrWant(t, me(200), `"viewer"`, "role")
	time.Sleep(5 * time.Millisecond)
	jwrWant(t, g.request(t, "PUT", path+"/disabled", g.admin, aaDisable, 200), "true", "disabled")
	if aaListRow(t, g, id).Get("disabled_at").Kind != jsvalue.String {
		t.Fatal("missing disable timestamp")
	}
	me(401)
	login(403)
	g.request(t, "PUT", path+"/disabled", g.admin, aaDisable, 409)
	t.Setenv("OSI_SCOPED_ACCESS", "0")
	me(401)
	t.Setenv("OSI_SCOPED_ACCESS", "1")
	g.request(t, "PUT", path+"/disabled", g.admin, aaEnable, 200)
	// Re-enabling does not restore the earlier session (#876); a fresh
	// sign-in does.
	me(401)
	token = "Bearer " + login(200).Get("token").MustString()
	jwrWant(t, me(200), `"viewer"`, "role")
	jwrWant(t, aaListRow(t, g, id), "null", "disabled_at")
	aaEvents(t, g, id, "1/researcher/0,2/viewer/0,3/viewer/1,4/viewer/0")
}

var aaRoutes = []struct{ name, method, path, body string }{
	{"create", "POST", aaUsers, aaCreate},
	{"role", "PUT", aaOther + "/role", aaRole},
	{"disabled", "PUT", aaOther + "/disabled", aaDisable},
	{"reset", "POST", aaOther + "/password-reset", aaReset},
}

func TestAdminAccountAuthorization(t *testing.T) {
	for _, tc := range aaRoutes {
		t.Run(tc.name, func(t *testing.T) {
			g := aaFixture(t)
			call := func(token string, status int) { t.Helper(); g.request(t, tc.method, tc.path, token, tc.body, status) }
			call("", 401)
			call(g.collab, 403)
			g.request(t, tc.method, tc.path+"/", g.admin, tc.body, 404)
			t.Setenv("OSI_SCOPED_ACCESS", "0")
			call(g.admin, 404)
			t.Setenv("OSI_SCOPED_ACCESS", "1")
			g.request(t, "GET", "/api/me", g.admin, "", 200)
			g.b.historyExec(t, "UPDATE users SET role='researcher' WHERE id=1")
			call(g.admin, 403)
			g.b.historyExec(t, disableFarmer)
			call(g.admin, 401)
			if got := jwrDB(t, g.b, "SELECT count(*)||'/'||sum(sync_version) FROM users"); got != "2/2" {
				t.Fatal(got)
			}
			aaEvents(t, g, grantUser, "")
		})
	}
}

func TestAdminAccountLastAdmin(t *testing.T) {
	for _, action := range []string{"role", "disabled"} {
		t.Run(action, func(t *testing.T) {
			g := aaFixture(t)
			// Account writes end sessions issued before them (#876); issue
			// real-time tokens after the fixture accounts exist, and pause so
			// the writes land in a later millisecond.
			g.admin = historySessionTokenAt(t, 1, "farmer", time.Now().UnixMilli())
			g.collab = historySessionTokenAt(t, 2, "collab", time.Now().UnixMilli())
			time.Sleep(5 * time.Millisecond)
			body, reason := aaRole, "Cannot remove the last enabled admin"
			if action == "disabled" {
				body, reason = aaDisable, "Cannot disable the last enabled admin"
			}
			self := func(status int) jsvalue.Value {
				t.Helper()
				return g.request(t, "PUT", aaSelf+"/"+action, g.admin, body, status)
			}
			jwrWant(t, self(409), fmt.Sprintf("%q", reason), "message")
			g.request(t, "PUT", aaOther+"/role", g.admin, `{"role":"admin"}`, 200)
			g.request(t, "PUT", aaOther+"/disabled", g.admin, aaDisable, 200)
			self(409)
			aaEvents(t, g, grantAdmin, "")
			g.request(t, "PUT", aaOther+"/disabled", g.admin, aaEnable, 200)
			self(200)
			// The change to the administrator's own account ends that session.
			self(401)
			// A fresh session sees the result: no longer an administrator, or disabled.
			after := 403
			if action == "disabled" {
				after = 401
			}
			g.request(t, "PUT", aaSelf+"/"+action, historySessionToken(t, 1, "farmer"), body, after)
			// The collaborator's earlier session ended with the changes to that
			// account; a fresh one is the remaining administrator.
			g.request(t, "GET", aaUsers, g.collab, "", 401)
			collab := historySessionToken(t, 2, "collab")
			g.request(t, "GET", aaUsers, collab, "", 200)
			g.request(t, "PUT", aaOther+"/"+action, collab, body, 409)
			if got := jwrDB(t, g.b, "SELECT count(*) FROM users WHERE role='admin' AND disabled_at IS NULL"); got != "1" {
				t.Fatal(got)
			}
		})
	}
}

func TestAdminAccountValidation(t *testing.T) {
	g := aaFixture(t)
	for _, body := range []string{`{"username":" ","password":"synthetic-only"}`, `{"username":"seedling","password":"tiny"}`, `{"username":"seedling","password":"synthetic-only","role":"operator"}`} {
		g.request(t, "POST", aaUsers, g.admin, body, 400)
	}
	g.request(t, "PUT", aaOther+"/role", g.admin, `{"role":"owner"}`, 400)
	g.request(t, "PUT", aaOther+"/disabled", g.admin, `{"disabled":1}`, 400)
	g.request(t, "POST", aaOther+"/password-reset", g.admin, `{"password":"tiny"}`, 400)
	for _, tc := range aaRoutes[1:] {
		g.request(t, tc.method, strings.Replace(tc.path, grantUser, "missing", 1), g.admin, tc.body, 404)
	}
	aaEvents(t, g, grantUser, "")
}

func TestAdminAccountPasswordReset(t *testing.T) {
	g := aaFixture(t)
	reset := aaOther + "/password-reset"
	for _, mode := range []string{"server", "unknown"} {
		g.b.historyExec(t, "UPDATE users SET auth_mode='"+mode+"' WHERE id=2")
		if mode == "server" {
			jwrWant(t, g.request(t, "POST", reset, g.admin, aaReset, 409), `"linked_account_password_reset_unsupported"`, "code")
		} else {
			g.request(t, "POST", reset, g.admin, aaReset, 500)
		}
	}
	if got := jwrDB(t, g.b, "SELECT sync_version FROM users WHERE id=2"); got != "1" {
		t.Fatal(got)
	}
	g.b.historyExec(t, "UPDATE users SET auth_mode='local' WHERE id=2")
	jwrWant(t, g.request(t, "POST", reset, g.admin, aaReset, 200), `{"success":true}`)
	old := `{"username":"collab","password":"synthetic-replacement"}`
	g.request(t, "POST", "/auth/login", "", old, 200)
	g.request(t, "POST", reset, g.admin, `{"password":"synthetic-new","temporary_password":"synthetic-ignored"}`, 200)
	g.request(t, "POST", "/auth/login", "", old, 401)
	g.request(t, "POST", "/auth/login", "", `{"username":"collab","password":"synthetic-new"}`, 200)
	if got := jwrDB(t, g.b, "SELECT sync_version FROM users WHERE id=2"); got != "3" {
		t.Fatal(got)
	}
	aaEvents(t, g, grantUser, "")
	// The reset helper rechecks the target if it becomes linked after preflight.
	change := adminAccountChange{action: "password-reset", target: grantUser, now: timestamp()}
	ctx := context.Background()
	if err := change.prepare(ctx, g.b.db, jsvalue.Obj(jsvalue.Property("password", jsvalue.Str("synthetic-only")))); err != nil {
		t.Fatal(err)
	}
	g.b.historyExec(t, "UPDATE users SET auth_mode='server' WHERE id=2")
	err := g.b.db.withImmediateTx(ctx, func(tx *farmConn) error { return change.apply(ctx, tx) })
	if refusal, ok := err.(*adminRefusal); !ok || refusal.status != 409 {
		t.Fatalf("mode changed: %v", err)
	}
}

func TestAdminAccountRollback(t *testing.T) {
	for _, tc := range aaRoutes {
		t.Run(tc.name, func(t *testing.T) {
			g := aaFixture(t)
			status := 409
			trigger := `CREATE TRIGGER aa_fail BEFORE INSERT ON sync_outbox BEGIN SELECT RAISE(ABORT,'synthetic failure'); END`
			if tc.name == "reset" {
				status = 500
				trigger = `CREATE TRIGGER aa_fail AFTER UPDATE OF password_hash ON users BEGIN SELECT RAISE(ABORT,'synthetic failure'); END`
			}
			g.b.historyExec(t, trigger)
			g.request(t, tc.method, tc.path, g.admin, tc.body, status)
			if got := jwrDB(t, g.b, `SELECT count(*) FROM users WHERE sync_version=1 AND password_hash='synthetic-unused' AND disabled_at IS NULL`); got != "2" {
				t.Fatal("user changed")
			}
			if got := jwrDB(t, g.b, "SELECT count(*) FROM users"); got != "2" {
				t.Fatal("insert survived")
			}
			if got := jwrDB(t, g.b, "SELECT count(*) FROM sync_outbox WHERE aggregate_type='USER'"); got != "0" {
				t.Fatal("event survived")
			}
		})
	}
}

func TestAdminAccountEmissionOff(t *testing.T) {
	g := aaFixture(t)
	g.b.historyExec(t, "UPDATE scoped_access_emit SET enabled=0 WHERE id=1")
	id := g.request(t, "POST", aaUsers, g.admin, aaCreate, 201).Get("user_uuid").MustString()
	g.request(t, "PUT", aaUsers+"/"+id+"/role", g.admin, aaRole, 200)
	g.request(t, "PUT", aaUsers+"/"+id+"/disabled", g.admin, aaDisable, 200)
	aaEvents(t, g, id, "")
}

// Either administrator can act first. The two changes must never both succeed.
func TestAdminAccountConcurrentLockout(t *testing.T) {
	g := aaFixture(t)
	g.request(t, "PUT", aaOther+"/role", g.admin, `{"role":"admin"}`, 200)
	// The promotion ends the collaborator's earlier session (#876); sign in again.
	collab := historySessionToken(t, 2, "collab")
	start := make(chan struct{})
	codes := make(chan int, 2)
	put := func(path, token, body string) {
		<-start
		codes <- historyPreferenceRequest(g.b, "PUT", path, token, "application/json", body).Code
	}
	go put(aaSelf+"/role", g.admin, aaRole)
	go put(aaOther+"/disabled", collab, aaDisable)
	close(start)
	first, second := <-codes, <-codes
	if !(first == 200 && second == 409 || first == 409 && second == 200) {
		t.Fatalf("concurrent responses %d and %d", first, second)
	}
	if got := jwrDB(t, g.b, "SELECT count(*) FROM users WHERE role='admin' AND disabled_at IS NULL"); got != "1" {
		t.Fatal(got)
	}
}
