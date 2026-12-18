package main

import (
	"fmt"
	"regexp"
	"strings"
	"testing"

	"osi-edge/internal/jsvalue"
)

const (
	grantAdmin = "aaaaaaaa-1111-4111-8111-111111111111"
	grantUser  = "bbbbbbbb-2222-4222-8222-222222222222"
)

type grantFixture struct {
	b                                         *backend
	admin, collab, path, body, resource, kind string
}

func newGrantFixture(t *testing.T, kind string) grantFixture {
	t.Helper()
	b, admin := jwrTestBackend(t, "1", jwrCollaborator,
		"UPDATE users SET role='admin',user_uuid='"+grantAdmin+"' WHERE id=1",
		"UPDATE users SET user_uuid='"+grantUser+"' WHERE id=2",
		jwrZone(1, jwrZoneA, "North"),
		"UPDATE scoped_access_emit SET enabled=1 WHERE id=1")
	resource := jwrZoneA
	if kind == "plot" {
		resource = jwrPlotA
		jwrSend(t, b, "POST", jwrPlots, admin, jwrPlotBody(resource, 0, "A", ""), 201)
	}
	body := fmt.Sprintf(`{"user_uuid":" %s ","%s_uuid":" %s "}`, grantUser, kind, resource)
	return grantFixture{b, admin, historySessionToken(t, 2, "collab"), "/api/grants/" + kind, body, resource, kind}
}

func (g grantFixture) request(t *testing.T, method, path, token, body string, status int) jsvalue.Value {
	t.Helper()
	w := historyPreferenceRequest(g.b, method, path, token, "application/json", body)
	if w.Code != status {
		t.Fatalf("%s %s = %d %s, want %d", method, path, w.Code, w.Body, status)
	}
	result, err := jsvalue.Parse(w.Body.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func (g grantFixture) create(t *testing.T) string {
	t.Helper()
	row := g.request(t, "POST", g.path, g.admin, g.body, 201)
	id := row.Get("assignment_uuid").MustString()
	if !regexp.MustCompile("^[0-9a-f]{32}$").MatchString(id) {
		t.Fatalf("assignment %q", id)
	}
	jwrWant(t, row, fmt.Sprintf("%q", grantUser), "user_uuid")
	jwrWant(t, row, fmt.Sprintf("%q", g.resource), g.kind+"_uuid")
	return id
}

func (g grantFixture) revoke(t *testing.T, id string) {
	t.Helper()
	row := g.request(t, "DELETE", g.path+"/"+id, g.admin, "", 200)
	jwrWant(t, row, "true", "success")
	jwrWant(t, row, fmt.Sprintf("%q", id), "assignment_uuid")
}

func TestMeGrantRevocation(t *testing.T) {
	for _, kind := range []string{"zone", "plot"} {
		t.Run(kind, func(t *testing.T) {
			g := newGrantFixture(t, kind)
			check := func(want string) {
				t.Helper()
				me := g.request(t, "GET", "/api/me", g.collab, "", 200)
				jwrWant(t, me, want, kind+"_uuids")
			}
			check("[]")
			id := g.create(t)
			check(fmt.Sprintf("[%q]", g.resource))
			if kind == "zone" {
				g.request(t, "PUT", "/api/irrigation-zones/1/config", g.collab, `{"cropType":"apple"}`, 200)
			} else {
				path := jwrPlots + "/" + g.resource
				body := jwrPlotBody(g.resource, 1, "A2", "")
				// EB17 still refuses the shipped route. Only the test seam exercises the underlying permission.
				jwrWant(t, g.request(t, "PUT", path, g.collab, body, 404), `"journal_module_disabled"`, "error")
				jwrSend(t, g.b, "PUT", path, g.collab, body, 200)
			}
			g.revoke(t, id)
			// Same session, without waiting for the 30 second scope cache to expire.
			if kind == "zone" {
				g.request(t, "PUT", "/api/irrigation-zones/1/config", g.collab, `{"cropType":"pear"}`, 404)
				if got := jwrDB(t, g.b, "SELECT crop_type FROM irrigation_zones WHERE id=1"); got != "apple" {
					t.Fatal(got)
				}
			} else {
				jwrSend(t, g.b, "PUT", jwrPlots+"/"+g.resource, g.collab, jwrPlotBody(g.resource, 2, "A3", ""), 404)
				if got := jwrDB(t, g.b, "SELECT plot_code FROM journal_plots WHERE plot_uuid=?", g.resource); got != "A2" {
					t.Fatal(got)
				}
			}
			check("[]")
			jwrWant(t, g.request(t, "GET", "/api/me", g.admin, "", 200), fmt.Sprintf("[%q]", g.resource), kind+"_uuids")
		})
	}
}

func TestGrantAuthorization(t *testing.T) {
	for _, kind := range []string{"zone", "plot"} {
		t.Run(kind, func(t *testing.T) {
			g := newGrantFixture(t, kind)
			id := g.create(t)
			refuse := func(token string, status int) {
				t.Helper()
				g.request(t, "POST", g.path, token, g.body, status)
				g.request(t, "DELETE", g.path+"/"+id, token, "", status)
			}
			refuse("", 401)
			refuse(g.collab, 403)
			t.Setenv("OSI_SCOPED_ACCESS", "0")
			refuse(g.admin, 404)
			t.Setenv("OSI_SCOPED_ACCESS", "1")
			g.request(t, "GET", "/api/me", g.admin, "", 200)
			g.b.historyExec(t, "UPDATE users SET role='researcher' WHERE id=1")
			refuse(g.admin, 403)
			g.b.historyExec(t, "UPDATE users SET role='admin',disabled_at='2026-01-02T00:00:00.000Z' WHERE id=1")
			refuse(g.admin, 401)
			if got := jwrDB(t, g.b, "SELECT count(*) FROM user_"+kind+"_assignments WHERE deleted_at IS NULL AND sync_version=1"); got != "1" {
				t.Fatal(got)
			}
		})
	}
}

func TestGrantValidation(t *testing.T) {
	for _, kind := range []string{"zone", "plot"} {
		t.Run(kind, func(t *testing.T) {
			g := newGrantFixture(t, kind)
			for _, body := range []string{`{"user_uuid":"x"}`, `{"` + kind + `_uuid":"x"}`, strings.Replace(g.body, g.resource, " ", 1)} {
				jwrWant(t, g.request(t, "POST", g.path, g.admin, body, 400), `"`+kind+`_uuid and user_uuid are required"`, "message")
			}
			for _, id := range []string{grantUser, g.resource} {
				g.request(t, "POST", g.path, g.admin, strings.Replace(g.body, id, "unknown", 1), 404)
			}
			g.request(t, "POST", g.path+"/", g.admin, g.body, 404)
			id := g.create(t)
			g.request(t, "POST", g.path, g.admin, g.body, 409)
			other := map[string]string{"zone": "plot", "plot": "zone"}[kind]
			g.request(t, "DELETE", "/api/grants/"+other+"/"+id, g.admin, "", 404)
			g.revoke(t, id)
			jwrWant(t, g.request(t, "DELETE", g.path+"/"+id, g.admin, "", 404), `"Grant not found"`, "message")
			if g.create(t) == id {
				t.Fatal("reused tombstone")
			}
		})
	}
}

func TestGrantOutbox(t *testing.T) {
	for _, kind := range []string{"zone", "plot"} {
		t.Run(kind, func(t *testing.T) {
			g := newGrantFixture(t, kind)
			id := g.create(t)
			g.revoke(t, id)
			aggregate := "USER_" + strings.ToUpper(kind) + "_ASSIGNMENT"
			if got := jwrDB(t, g.b, "SELECT count(*) FROM sync_outbox WHERE aggregate_key=?", id); got != "2" {
				t.Fatal(got)
			}
			for i, suffix := range []string{"_UPSERTED", "_DELETED"} {
				query := `SELECT count(*) FROM user_` + kind + `_assignments a JOIN sync_outbox o ON o.aggregate_key=a.assignment_uuid
 WHERE a.assignment_uuid=? AND a.sync_version=2 AND a.deleted_at=a.updated_at AND a.assigned_by_user_uuid=?
 AND o.aggregate_type=? AND o.op=? AND o.sync_version=? AND o.gateway_device_eui=?
 AND json_extract(o.payload_json,'$.assignment_uuid')=a.assignment_uuid
 AND json_extract(o.payload_json,'$.user_uuid')=?
 AND json_extract(o.payload_json,'$.` + kind + `_uuid')=?
 AND json_extract(o.payload_json,'$.sync_version')=o.sync_version
 AND json_extract(o.payload_json,'$.occurred_at')=o.occurred_at`
				if i == 0 {
					query += ` AND o.occurred_at=a.created_at AND json_extract(o.payload_json,'$.assigned_by_user_uuid')=a.assigned_by_user_uuid`
				} else {
					query += ` AND o.occurred_at=a.deleted_at AND json_extract(o.payload_json,'$.deleted_at')=a.deleted_at`
				}
				if got := jwrDB(t, g.b, query, id, grantAdmin, aggregate, aggregate+suffix, i+1, jwrTestGateway, grantUser, g.resource); got != "1" {
					t.Fatalf("%s matched %s events", suffix, got)
				}
			}
			g.b.historyExec(t, "UPDATE scoped_access_emit SET enabled=0 WHERE id=1")
			silent := g.create(t)
			g.revoke(t, silent)
			if got := jwrDB(t, g.b, "SELECT count(*) FROM sync_outbox WHERE aggregate_key=?", silent); got != "0" {
				t.Fatal(got)
			}
		})
	}
}

func TestGrantRollback(t *testing.T) {
	for _, kind := range []string{"zone", "plot"} {
		t.Run(kind, func(t *testing.T) {
			g := newGrantFixture(t, kind)
			const fail = `CREATE TRIGGER grant_failure BEFORE INSERT ON sync_outbox BEGIN SELECT RAISE(ABORT,'synthetic queue failure'); END`
			g.b.historyExec(t, fail)
			g.request(t, "POST", g.path, g.admin, g.body, 409)
			if got := jwrDB(t, g.b, "SELECT count(*) FROM user_"+kind+"_assignments"); got != "0" {
				t.Fatal(got)
			}
			g.b.historyExec(t, "DROP TRIGGER grant_failure")
			id := g.create(t)
			g.b.historyExec(t, fail)
			g.request(t, "DELETE", g.path+"/"+id, g.admin, "", 409)
			if got := jwrDB(t, g.b, "SELECT count(*) FROM user_"+kind+"_assignments WHERE assignment_uuid=? AND sync_version=1 AND deleted_at IS NULL", id); got != "1" {
				t.Fatal(got)
			}
			jwrWant(t, g.request(t, "GET", "/api/me", g.collab, "", 200), fmt.Sprintf("[%q]", g.resource), kind+"_uuids")
			g.b.historyExec(t, "DROP TRIGGER grant_failure")
			g.revoke(t, id)
		})
	}
}
