package main

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"osi-edge/internal/jsvalue"
)

const (
	jwrTestGateway = "0016C001F1000001"
	jwrPlotA       = "aaaaaaaa-0000-4000-8000-000000000001"
	jwrPlotB       = "aaaaaaaa-0000-4000-8000-000000000002"
	jwrPlotC       = "aaaaaaaa-0000-4000-8000-000000000003"
	jwrGroupA      = "bbbbbbbb-0000-4000-8000-000000000001"
	jwrActivity    = "cccccccc-0000-4000-8000-000000000001"
	jwrUnit        = "cccccccc-0000-4000-8000-000000000002"
	jwrNumber      = "cccccccc-0000-4000-8000-000000000003"
	jwrChoiceAttr  = "cccccccc-0000-4000-8000-000000000004"
	jwrChoice      = "cccccccc-0000-4000-8000-000000000005"
	jwrUnused      = "cccccccc-0000-4000-8000-000000000009"
	jwrZoneA       = "11111111-1111-4111-8111-111111111111"
	jwrZoneB       = "22222222-2222-4222-8222-222222222222"
	jwrZoneC       = "33333333-3333-4333-8333-333333333333"
	jwrPlots       = "/api/journal/plots"
	jwrGroups      = "/api/journal/plot-groups"
	jwrVocab       = "/api/journal/custom-vocab"
)

const jwrCollaborator = `INSERT INTO users(id,username,password_hash,created_at,role,user_uuid) VALUES(2,'collab','synthetic-unused','2026-01-01T00:00:00.000Z','researcher','user-b-account')`

func jwrZone(id int, uuid, name string) string {
	return fmt.Sprintf(`INSERT INTO irrigation_zones(id,name,user_id,zone_uuid,gateway_device_eui) VALUES(%d,'%s',1,'%s','%s')`,
		id, name, uuid, jwrTestGateway)
}

func jwrTestBackend(t *testing.T, scoped string, statements ...string) (*backend, string) {
	t.Helper()
	t.Setenv("DEVICE_EUI", jwrTestGateway)
	t.Setenv("DEVICE_EUI_CONFIDENCE", "authoritative")
	t.Setenv("DEVICE_EUI_SOURCE", "concentratord")
	return newHistoryWorkspacesBackend(t, scoped, statements...), historySessionToken(t, 1, "farmer")
}

func jwrSend(t *testing.T, b *backend, method, path, token, body string, status int) jsvalue.Value {
	t.Helper()
	w := journalWriteRequest(t, b, method, path, token, body)
	if w.Code != status {
		t.Fatalf("%s %s = %d %s, want %d", method, path, w.Code, w.Body.String(), status)
	}
	value, err := jsvalue.Parse(w.Body.Bytes())
	if err != nil {
		t.Fatalf("%s %s: %v in %q", method, path, err, w.Body.String())
	}
	return value
}

// jwrJSON is the JSON text at a dot-free key path.
func jwrJSON(t *testing.T, value jsvalue.Value, path ...string) string {
	t.Helper()
	for _, key := range path {
		value = value.Get(key)
	}
	if value.Kind == jsvalue.Undefined {
		return "undefined"
	}
	text, err := jsvalue.Stringify(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(text)
}

func jwrWant(t *testing.T, value jsvalue.Value, want string, path ...string) {
	t.Helper()
	if got := jwrJSON(t, value, path...); got != want {
		t.Fatalf("%s = %s, want %s", strings.Join(path, "."), got, want)
	}
}

func jwrDB(t *testing.T, b *backend, query string, args ...any) string {
	t.Helper()
	var out string
	if err := b.db.QueryRowContext(context.Background(), query, args...).Scan(&out); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return out
}

// jwrState changes with any resource row, resource version or Journal event.
func jwrState(t *testing.T, b *backend) string {
	t.Helper()
	return jwrDB(t, b, `SELECT json_array(
		(SELECT json_array(count(*),total(sync_version),total(active)) FROM journal_plots),
		(SELECT json_array(count(*),group_concat(layout_code)) FROM journal_plot_settings),
		(SELECT json_array(count(*),total(sync_version),count(resolved_at)) FROM journal_plot_groups),
		(SELECT count(*) FROM journal_plot_group_members),
		(SELECT json_array(count(*),total(sync_version)) FROM journal_vocab),
		(SELECT count(*) FROM journal_vocab_mappings),
		(SELECT count(*) FROM sync_outbox WHERE aggregate_type LIKE 'JOURNAL%'))`)
}

func jwrEvents(t *testing.T, b *backend, key string) string {
	t.Helper()
	return jwrDB(t, b, `SELECT coalesce(group_concat(aggregate_type||' '||op||' '||sync_version,';'),'')
		FROM (SELECT * FROM sync_outbox WHERE aggregate_key=? ORDER BY sync_version)`, key)
}

// jwrRefused sends a request that must fail and leave no trace.
func jwrRefused(t *testing.T, b *backend, method, path, token, body string, status int, code string) jsvalue.Value {
	t.Helper()
	before := jwrState(t, b)
	got := jwrSend(t, b, method, path, token, body, status)
	jwrWant(t, got, `"`+code+`"`, "error")
	if after := jwrState(t, b); after != before {
		t.Fatalf("refused request changed state: %s, was %s", after, before)
	}
	return got
}

func jwrPlotBody(id string, base int, code, extra string) string {
	body := fmt.Sprintf(`{"plot_uuid":"%s","base_sync_version":%d,"plot_code":"%s","layout_code":"open_field"`, id, base, code)
	if extra != "" {
		body += "," + extra
	}
	return body + "}"
}

func jwrGroupBody(base int, resolved bool, members ...string) string {
	list := ""
	if len(members) > 0 {
		list = `"` + strings.Join(members, `","`) + `"`
	}
	return fmt.Sprintf(`{"group_uuid":"%s","base_sync_version":%d,"label":" Block trial ","resolved":%t,"members":[%s]}`,
		jwrGroupA, base, resolved, list)
}

func jwrVocabBody(id string, base int, fields string) string {
	return fmt.Sprintf(`{"custom_field_uuid":"%s","base_sync_version":%d,"labels":{"en":"Term"},%s}`, id, base, fields)
}

type jwrCase struct {
	name, method, path, body string
	status                   int
	code                     string
}

func jwrRefusals(t *testing.T, b *backend, token string, cases []jwrCase) {
	t.Helper()
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			jwrRefused(t, b, c.method, c.path, token, c.body, c.status, c.code)
		})
	}
}

// 15 subtests: 4 sequential, 11 refusals.
func TestJournalWriteResourcePlot(t *testing.T) {
	b, token := jwrTestBackend(t, "0", jwrZone(10, jwrZoneA, "North"))
	createdAt := ""

	t.Run("create stores plot, settings and event", func(t *testing.T) {
		got := jwrSend(t, b, "POST", jwrPlots, token, jwrPlotBody(jwrPlotA, 0, "North A",
			`"name":"  North  ","area_m2":"12.5","context_json":"{\"block\":\"1\"}"`), 201)
		jwrWant(t, got, `true`, "created")
		jwrWant(t, got, `1`, "plot", "sync_version")
		jwrWant(t, got, `"North"`, "plot", "name")
		jwrWant(t, got, `12.5`, "plot", "area_m2")
		jwrWant(t, got, `[]`, "plot", "active_crop_cycles")
		jwrWant(t, got, `false`, "plot", "zone_has_weather_source")
		jwrWant(t, got, `"{\"block\":\"1\"}"`, "plot", "settings", "context_json")
		jwrWant(t, got, `"owner-a-account"`, "plot", "owner_user_uuid")
		if got.Get("outbox_event_uuid").Kind != jsvalue.String {
			t.Fatalf("no outbox event uuid: %s", jwrJSON(t, got))
		}
		if events := jwrEvents(t, b, jwrPlotA); events != "JOURNAL_PLOT JOURNAL_PLOT_UPSERTED 1" {
			t.Fatalf("events = %q", events)
		}
		stored := jwrDB(t, b, `SELECT json_extract(payload_json,'$.plot_code')||' '||json_extract(payload_json,'$.settings.layout_code')||' '||
			json_extract(payload_json,'$.gateway_device_eui') FROM sync_outbox WHERE aggregate_key=?`, jwrPlotA)
		if stored != "North A open_field "+jwrTestGateway {
			t.Fatalf("payload = %q", stored)
		}
		createdAt = got.Get("plot").Get("created_at").MustString()
	})

	t.Run("update bumps the version and keeps the creation time", func(t *testing.T) {
		got := jwrSend(t, b, "PUT", jwrPlots+"/"+jwrPlotA, token, jwrPlotBody(jwrPlotA, 1, "North A2", `"station_code":"S1"`), 200)
		jwrWant(t, got, `false`, "created")
		jwrWant(t, got, `2`, "plot", "sync_version")
		jwrWant(t, got, `2`, "plot", "settings", "sync_version")
		jwrWant(t, got, `null`, "plot", "name")
		jwrWant(t, got, `"`+createdAt+`"`, "plot", "created_at")
		if events := jwrEvents(t, b, jwrPlotA); events != "JOURNAL_PLOT JOURNAL_PLOT_UPSERTED 1;JOURNAL_PLOT JOURNAL_PLOT_UPSERTED 2" {
			t.Fatalf("events = %q", events)
		}
		principal, failure := b.journalPrincipal(context.Background(), token)
		if failure != nil {
			t.Fatal(failure)
		}
		listed, err := b.listJournalPlots(context.Background(), b.db, principal, false)
		if err != nil {
			t.Fatal(err)
		}
		if plots := listed.Get("plots").List; len(plots) != 1 || jwrJSON(t, plots[0]) != jwrJSON(t, got, "plot") {
			t.Fatalf("readback = %s, response %s", jwrJSON(t, listed), jwrJSON(t, got, "plot"))
		}
	})

	t.Run("create for an occupied zone answers the existing plot", func(t *testing.T) {
		first := jwrSend(t, b, "POST", jwrPlots, token, jwrPlotBody(jwrPlotB, 0, "Zoned", `"zone_uuid":"`+jwrZoneA+`"`), 201)
		jwrWant(t, first, `true`, "created")
		before := jwrState(t, b)
		again := jwrSend(t, b, "POST", jwrPlots, token, jwrPlotBody(jwrPlotC, 0, "Zoned again", `"zone_uuid":"`+jwrZoneA+`"`), 201)
		jwrWant(t, again, `false`, "created")
		jwrWant(t, again, `"`+jwrPlotB+`"`, "plot", "plot_uuid")
		jwrWant(t, again, `undefined`, "outbox_event_uuid")
		if after := jwrState(t, b); after != before {
			t.Fatalf("state = %s, was %s", after, before)
		}
	})

	t.Run("a second plot cannot move into the zone", func(t *testing.T) {
		jwrRefused(t, b, "PUT", jwrPlots+"/"+jwrPlotA, token,
			jwrPlotBody(jwrPlotA, 2, "North A2", `"zone_uuid":"`+jwrZoneA+`"`), 409, "zone_plot_conflict")
	})

	jwrRefusals(t, b, token, []jwrCase{
		{"stale version", "PUT", jwrPlots + "/" + jwrPlotA, jwrPlotBody(jwrPlotA, 1, "North A2", ""), 409, "stale_version"},
		{"create with a base version", "POST", jwrPlots, jwrPlotBody(jwrPlotC, 1, "C", ""), 409, "stale_version"},
		{"path and body differ", "PUT", jwrPlots + "/" + jwrPlotA, jwrPlotBody(jwrPlotB, 2, "C", ""), 400, "path_body_mismatch"},
		{"unknown plot", "PUT", jwrPlots + "/" + jwrPlotC, jwrPlotBody(jwrPlotC, 1, "C", ""), 404, "not_found"},
		{"unknown zone", "POST", jwrPlots, jwrPlotBody(jwrPlotC, 0, "C", `"zone_uuid":"`+jwrZoneB+`"`), 404, "not_found"},
		{"inactive layout version", "POST", jwrPlots, jwrPlotBody(jwrPlotC, 0, "C", `"layout_version":999`), 422, "invalid_layout"},
		{"area not positive", "POST", jwrPlots, jwrPlotBody(jwrPlotC, 0, "C", `"area_m2":0`), 422, "invalid_area"},
		{"active out of range", "POST", jwrPlots, jwrPlotBody(jwrPlotC, 0, "C", `"active":2`), 422, "invalid_active"},
		{"context is not an object", "POST", jwrPlots, jwrPlotBody(jwrPlotC, 0, "C", `"context_json":"[]"`), 422, "invalid_type"},
		{"blank plot code", "POST", jwrPlots, jwrPlotBody(jwrPlotC, 0, "   ", ""), 422, "required"},
		{"plot code in use", "POST", jwrPlots, jwrPlotBody(jwrPlotC, 0, "Zoned", ""), 409, "plot_code_conflict"},
	})
}

// 12 subtests: 6 sequential, 6 refusals.
func TestJournalWriteResourcePlotGroup(t *testing.T) {
	b, token := jwrTestBackend(t, "0")
	jwrSend(t, b, "POST", jwrPlots, token, jwrPlotBody(jwrPlotA, 0, "A", ""), 201)
	jwrSend(t, b, "POST", jwrPlots, token, jwrPlotBody(jwrPlotB, 0, "B", ""), 201)
	jwrSend(t, b, "POST", jwrPlots, token, strings.Replace(jwrPlotBody(jwrPlotC, 0, "C", ""), "open_field", "greenhouse", 1), 201)
	both := `["` + jwrPlotA + `","` + jwrPlotB + `"]`
	path := jwrGroups + "/" + jwrGroupA

	t.Run("create sorts members and emits one event", func(t *testing.T) {
		got := jwrSend(t, b, "POST", jwrGroups, token, jwrGroupBody(0, false, jwrPlotB, jwrPlotA), 201)
		jwrWant(t, got, `true`, "created")
		jwrWant(t, got, `"Block trial"`, "plot_group", "label")
		jwrWant(t, got, both, "plot_group", "members")
		jwrWant(t, got, `null`, "plot_group", "resolved_at")
		jwrWant(t, got, `"owner-a-account"`, "plot_group", "created_by_principal_uuid")
		if events := jwrEvents(t, b, jwrGroupA); events != "JOURNAL_PLOT_GROUP JOURNAL_PLOT_GROUP_UPSERTED 1" {
			t.Fatalf("events = %q", events)
		}
		principal, failure := b.journalPrincipal(context.Background(), token)
		if failure != nil {
			t.Fatal(failure)
		}
		listed, err := b.listJournalPlotGroups(context.Background(), b.db, principal, false)
		if err != nil {
			t.Fatal(err)
		}
		if groups := listed.Get("plot_groups").List; len(groups) != 1 || jwrJSON(t, groups[0]) != jwrJSON(t, got, "plot_group") {
			t.Fatalf("readback = %s, response %s", jwrJSON(t, listed), jwrJSON(t, got, "plot_group"))
		}
	})

	t.Run("an unresolved member cannot be deactivated", func(t *testing.T) {
		jwrRefused(t, b, "PUT", jwrPlots+"/"+jwrPlotB, token, jwrPlotBody(jwrPlotB, 1, "B", `"active":0`), 409, "plot_in_unresolved_group")
	})

	t.Run("an unresolved member cannot change layout", func(t *testing.T) {
		jwrRefused(t, b, "PUT", jwrPlots+"/"+jwrPlotB, token,
			strings.Replace(jwrPlotBody(jwrPlotB, 1, "B", ""), "open_field", "greenhouse", 1), 409, "heterogeneous_group")
	})

	t.Run("resolve records who and when", func(t *testing.T) {
		got := jwrSend(t, b, "PUT", path, token, jwrGroupBody(1, true, jwrPlotA, jwrPlotB), 200)
		jwrWant(t, got, `false`, "created")
		jwrWant(t, got, `2`, "plot_group", "sync_version")
		jwrWant(t, got, `"owner-a-account"`, "plot_group", "resolved_by_principal_uuid")
		if got.Get("plot_group").Get("resolved_at").Kind != jsvalue.String {
			t.Fatalf("resolved_at: %s", jwrJSON(t, got))
		}
	})

	t.Run("resolved membership is frozen", func(t *testing.T) {
		jwrRefused(t, b, "PUT", path, token, jwrGroupBody(2, true, jwrPlotA), 409, "resolved_group_members_frozen")
	})

	t.Run("a resolved group keeps an archived member", func(t *testing.T) {
		jwrSend(t, b, "PUT", jwrPlots+"/"+jwrPlotB, token, jwrPlotBody(jwrPlotB, 1, "B", `"active":0`), 200)
		got := jwrSend(t, b, "PUT", path, token, jwrGroupBody(2, true, jwrPlotA, jwrPlotB), 200)
		jwrWant(t, got, both, "plot_group", "members")
		jwrWant(t, got, `3`, "plot_group", "sync_version")
		jwrRefused(t, b, "PUT", path, token, jwrGroupBody(3, false, jwrPlotA, jwrPlotB), 404, "not_found")
	})

	other := strings.Replace(jwrGroupBody(0, false), jwrGroupA, "bbbbbbbb-0000-4000-8000-000000000002", 1)
	with := func(members string) string { return strings.Replace(other, `"members":[]`, members, 1) }
	jwrRefusals(t, b, token, []jwrCase{
		{"empty active group", "POST", jwrGroups, other, 422, "empty_active_group"},
		{"members are not an array", "POST", jwrGroups, with(`"members":"x"`), 422, "invalid_members"},
		{"duplicate member", "POST", jwrGroups, with(`"members":["` + jwrPlotA + `","` + jwrPlotA + `"]`), 422, "duplicate_member"},
		{"mixed layouts", "POST", jwrGroups, with(`"members":["` + jwrPlotA + `","` + jwrPlotC + `"]`), 422, "heterogeneous_group"},
		{"resolved is not boolean", "POST", jwrGroups, strings.Replace(other, `"resolved":false`, `"resolved":0`, 1), 422, "invalid_resolved"},
		{"stale version", "PUT", path, jwrGroupBody(1, true, jwrPlotA, jwrPlotB), 409, "stale_version"},
	})
}

// 21 subtests: 7 sequential, 14 refusals.
func TestJournalWriteResourceVocab(t *testing.T) {
	b, token := jwrTestBackend(t, "0")
	depth := `"kind":"unit","quantity_kind":"operation_depth","basis":"operation_depth","constraints":{"dimension":"length_operation_depth","to_canonical":{"unit_code":"unit.cm_operation_depth","scale":0.1,"offset":0}}`
	mapping := `{"scheme_uri":"https://example.org/s","scheme_version":"1","mapping_role":"concept","external_id":"x1"}`
	path := func(id string) string { return jwrVocab + "/" + id }

	t.Run("create activity with a mapping", func(t *testing.T) {
		got := jwrSend(t, b, "POST", jwrVocab, token, jwrVocabBody(jwrActivity, 0, `"kind":"activity","mappings":[`+mapping+`]`), 201)
		jwrWant(t, got, `true`, "created")
		jwrWant(t, got, `"custom.`+jwrActivity+`"`, "custom_vocab", "code")
		jwrWant(t, got, `"{\"en\":\"Term\"}"`, "custom_vocab", "labels_json")
		jwrWant(t, got, `null`, "custom_vocab", "constraints_json")
		jwrWant(t, got, `1`, "custom_vocab", "active")
		if rows := got.Get("custom_vocab").Get("mappings").List; len(rows) != 1 || jwrJSON(t, rows[0], "mapping_relation") != `"exact"` {
			t.Fatalf("mappings: %s", jwrJSON(t, got))
		}
		if events := jwrEvents(t, b, jwrActivity); events != "JOURNAL_VOCAB JOURNAL_VOCAB_UPSERTED 1" {
			t.Fatalf("events = %q", events)
		}
		principal, failure := b.journalPrincipal(context.Background(), token)
		if failure != nil {
			t.Fatal(failure)
		}
		catalog, err := b.readJournalCatalog(context.Background(), principal, false)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(jwrJSON(t, catalog, "vocab"), "custom."+jwrActivity) {
			t.Fatal("custom term missing from the catalog")
		}
	})

	t.Run("update replaces the mappings", func(t *testing.T) {
		got := jwrSend(t, b, "PUT", path(jwrActivity), token, jwrVocabBody(jwrActivity, 1, `"kind":"activity","sort_order":7,"icon_key":" net "`), 200)
		jwrWant(t, got, `false`, "created")
		jwrWant(t, got, `2`, "custom_vocab", "sync_version")
		jwrWant(t, got, `7`, "custom_vocab", "sort_order")
		jwrWant(t, got, `"net"`, "custom_vocab", "icon_key")
		jwrWant(t, got, `[]`, "custom_vocab", "mappings")
	})

	t.Run("unit, numeric attribute, choice attribute and choice", func(t *testing.T) {
		jwrSend(t, b, "POST", jwrVocab, token, jwrVocabBody(jwrUnit, 0, depth), 201)
		jwrSend(t, b, "POST", jwrVocab, token, jwrVocabBody(jwrNumber, 0,
			`"kind":"attribute","value_type":"number","quantity_kind":"operation_depth","basis":"operation_depth","default_unit_code":"unit.cm_operation_depth","constraints":{"min":0}`), 201)
		jwrSend(t, b, "POST", jwrVocab, token, jwrVocabBody(jwrChoiceAttr, 0, `"kind":"attribute","value_type":"choice"`), 201)
		got := jwrSend(t, b, "POST", jwrVocab, token, jwrVocabBody(jwrChoice, 0, `"kind":"choice","parent_code":"custom.`+jwrChoiceAttr+`"`), 201)
		jwrWant(t, got, `"custom.`+jwrChoiceAttr+`"`, "custom_vocab", "parent_code")
	})

	t.Run("an unused unit conversion may change", func(t *testing.T) {
		got := jwrSend(t, b, "PUT", path(jwrUnit), token, jwrVocabBody(jwrUnit, 1, strings.Replace(depth, `"scale":0.1`, `"scale":0.2`, 1)), 200)
		jwrWant(t, got, `2`, "custom_vocab", "sync_version")
	})

	historyRun(t, b,
		`INSERT INTO journal_entries(entry_uuid,owner_user_uuid,user_id,author_principal_uuid,activity_code,template_code,
			template_version,layout_code,layout_version,catalog_version,occurred_start,occurred_timezone,occurred_utc_offset_minutes,
			recorded_at,origin,status,gateway_device_eui,created_at,updated_at)
			VALUES('dddddddd-0000-4000-8000-000000000001','owner-a-account',1,'owner-a-account','custom.`+jwrActivity+`','farmer_quick',1,
			'open_field',1,1,'2026-01-02T00:00:00.000Z','UTC',0,'2026-01-02T00:00:00.000Z','edge-ui','final','`+jwrTestGateway+`',
			'2026-01-02T00:00:00.000Z','2026-01-02T00:00:00.000Z')`,
		`INSERT INTO journal_entry_values(entry_uuid,attribute_code,value_num,unit_code)
			VALUES('dddddddd-0000-4000-8000-000000000001','custom.`+jwrNumber+`',1,'custom.`+jwrUnit+`')`)

	t.Run("a used term keeps its kind", func(t *testing.T) {
		got := jwrRefused(t, b, "PUT", path(jwrActivity), token,
			jwrVocabBody(jwrActivity, 2, `"kind":"choice","parent_code":"custom.`+jwrChoiceAttr+`"`), 409, "semantic_fields_frozen")
		jwrWant(t, got, `"kind"`, "details", "field")
	})

	t.Run("a used unit keeps its conversion", func(t *testing.T) {
		got := jwrRefused(t, b, "PUT", path(jwrUnit), token, jwrVocabBody(jwrUnit, 2, depth), 409, "semantic_fields_frozen")
		jwrWant(t, got, `"conversion"`, "details", "field")
	})

	t.Run("a used term may still be relabelled and retired", func(t *testing.T) {
		got := jwrSend(t, b, "PUT", path(jwrActivity), token, jwrVocabBody(jwrActivity, 2, `"kind":"activity","active":0`), 200)
		jwrWant(t, got, `0`, "custom_vocab", "active")
		jwrWant(t, got, `3`, "custom_vocab", "sync_version")
	})

	post := func(name, fields string, status int, code string) jwrCase {
		return jwrCase{name, "POST", jwrVocab, jwrVocabBody(jwrUnused, 0, fields), status, code}
	}
	jwrRefusals(t, b, token, []jwrCase{
		post("unknown kind", `"kind":"thing"`, 422, "invalid_kind"),
		post("attribute without value type", `"kind":"attribute"`, 422, "invalid_value_type"),
		post("choice without parent", `"kind":"choice"`, 422, "parent_required"),
		post("missing custom parent", `"kind":"choice","parent_code":"custom.`+jwrUnused+`"`, 422, "missing_custom_dependency"),
		post("parent is not a choice attribute", `"kind":"choice","parent_code":"custom.`+jwrNumber+`"`, 422, "invalid_parent"),
		post("field irrelevant to the kind", `"kind":"activity","basis":"x"`, 422, "invalid_irrelevant_field"),
		post("unsupported constraint", `"kind":"activity","constraints":{"min":1}`, 422, "invalid_constraints"),
		post("unit without conversion facts", `"kind":"unit","constraints":{"dimension":"d","to_canonical":{}}`, 422, "invalid_unit_contract"),
		post("default unit is not canonical", `"kind":"attribute","value_type":"number","quantity_kind":"operation_depth","basis":"operation_depth","default_unit_code":"custom.`+jwrUnit+`"`, 422, "invalid_numeric_contract"),
		post("duplicate mapping", `"kind":"activity","mappings":[`+mapping+`,`+mapping+`]`, 422, "duplicate_mapping"),
		post("labels are not an object", `"kind":"activity","labels_json":"[]"`, 422, "invalid_json"),
		post("code not derived from uuid", `"kind":"activity","code":"custom.x"`, 422, "invalid_code"),
		{"stale version", "PUT", path(jwrActivity), jwrVocabBody(jwrActivity, 1, `"kind":"activity"`), 409, "stale_version"},
		{"path and body differ", "PUT", path(jwrActivity), jwrVocabBody(jwrUnused, 3, `"kind":"activity"`), 400, "path_body_mismatch"},
	})
}

// 3 subtests.
func TestJournalWriteResourceRollback(t *testing.T) {
	for _, c := range []struct{ name, path, body string }{
		{"plot", jwrPlots, jwrPlotBody(jwrPlotC, 0, "C", "")},
		{"plot group", jwrGroups, jwrGroupBody(0, false, jwrPlotA)},
		{"custom vocabulary", jwrVocab, jwrVocabBody(jwrActivity, 0, `"kind":"activity","mappings":[{"scheme_uri":"u","scheme_version":"1","mapping_role":"concept","external_id":"e"}]`)},
	} {
		t.Run(c.name, func(t *testing.T) {
			b, token := jwrTestBackend(t, "0")
			jwrSend(t, b, "POST", jwrPlots, token, jwrPlotBody(jwrPlotA, 0, "A", ""), 201)
			historyRun(t, b, `CREATE TRIGGER jwr_refuse_outbox BEFORE INSERT ON sync_outbox WHEN NEW.aggregate_type LIKE 'JOURNAL%' BEGIN SELECT RAISE(ABORT,'synthetic outbox failure'); END`)
			jwrRefused(t, b, "POST", c.path, token, c.body, 500, "internal_error")
		})
	}
}

// 6 subtests.
func TestJournalWriteResourceScoped(t *testing.T) {
	grant := `INSERT INTO user_plot_assignments(assignment_uuid,user_uuid,plot_uuid,created_at) VALUES('grant-%d','user-b-account','%s','2026-01-01T00:00:00.000Z')`
	setup := func(t *testing.T, scoped string, statements ...string) (*backend, string, string) {
		t.Helper()
		b, owner := jwrTestBackend(t, scoped, append([]string{jwrCollaborator, jwrZone(10, jwrZoneA, "North")}, statements...)...)
		jwrSend(t, b, "POST", jwrPlots, owner, jwrPlotBody(jwrPlotA, 0, "A", ""), 201)
		return b, owner, historySessionToken(t, 2, "collab")
	}

	t.Run("legacy account cannot reach another account's plot", func(t *testing.T) {
		b, _, collab := setup(t, "0", fmt.Sprintf(grant, 1, jwrPlotA))
		jwrRefused(t, b, "PUT", jwrPlots+"/"+jwrPlotA, collab, jwrPlotBody(jwrPlotA, 1, "A2", ""), 404, "not_found")
	})

	t.Run("granted collaborator edits the owner's plot", func(t *testing.T) {
		b, _, collab := setup(t, "1", fmt.Sprintf(grant, 1, jwrPlotA))
		got := jwrSend(t, b, "PUT", jwrPlots+"/"+jwrPlotA, collab, jwrPlotBody(jwrPlotA, 1, "A2", ""), 200)
		jwrWant(t, got, `"owner-a-account"`, "plot", "owner_user_uuid")
		jwrWant(t, got, `"user-b-account"`, "plot", "settings", "updated_by_principal_uuid")
	})

	t.Run("ungranted plot is refused", func(t *testing.T) {
		b, _, collab := setup(t, "1")
		before := jwrState(t, b)
		jwrSend(t, b, "PUT", jwrPlots+"/"+jwrPlotA, collab, jwrPlotBody(jwrPlotA, 1, "A2", ""), 404)
		if after := jwrState(t, b); after != before {
			t.Fatalf("state = %s, was %s", after, before)
		}
	})

	t.Run("grants do not allow creating the owner's plot group", func(t *testing.T) {
		b, _, collab := setup(t, "1", fmt.Sprintf(grant, 1, jwrPlotA))
		jwrRefused(t, b, "POST", jwrGroups, collab, jwrGroupBody(0, false, jwrPlotA), 403, "forbidden")
	})

	t.Run("a zone grant creates the plot for the zone owner", func(t *testing.T) {
		b, _, collab := setup(t, "1", `INSERT INTO user_zone_assignments(assignment_uuid,user_uuid,zone_uuid,created_at)
			VALUES('zone-grant','user-b-account','`+jwrZoneA+`','2026-01-01T00:00:00.000Z')`)
		got := jwrSend(t, b, "POST", jwrPlots, collab, jwrPlotBody(jwrPlotB, 0, "Zoned", `"zone_uuid":"`+jwrZoneA+`"`), 201)
		jwrWant(t, got, `"owner-a-account"`, "plot", "owner_user_uuid")
	})

	t.Run("custom vocabulary stays with its author", func(t *testing.T) {
		b, owner, collab := setup(t, "1")
		got := jwrSend(t, b, "POST", jwrVocab, collab, jwrVocabBody(jwrActivity, 0, `"kind":"activity"`), 201)
		jwrWant(t, got, `"user-b-account"`, "custom_vocab", "owner_user_uuid")
		jwrRefused(t, b, "PUT", jwrVocab+"/"+jwrActivity, owner, jwrVocabBody(jwrActivity, 1, `"kind":"activity"`), 404, "not_found")
	})
}

// 5 subtests.
func TestJournalWriteResourceEnsureZonePlot(t *testing.T) {
	b, token := jwrTestBackend(t, "0",
		jwrZone(10, jwrZoneA, "Île Nord №2"), jwrZone(11, jwrZoneB, "ile nord no2"), jwrZone(12, jwrZoneC, "東"))
	principal, failure := b.journalPrincipal(context.Background(), token)
	if failure != nil {
		t.Fatal(failure)
	}
	ensure := func(zone, body string) (string, error) {
		input, err := jsvalue.Parse([]byte(body))
		if err != nil {
			t.Fatal(err)
		}
		id := ""
		err = b.db.withImmediateTx(context.Background(), func(tx *farmConn) error {
			var ensureErr error
			id, ensureErr = journalWrite{ctx: context.Background(), tx: tx, p: principal}.ensureZonePlot(zone, input)
			return ensureErr
		})
		return id, err
	}
	code := func(t *testing.T, id string) string {
		t.Helper()
		return jwrDB(t, b, "SELECT plot_code FROM journal_plots WHERE plot_uuid=?", id)
	}
	const layout = `{"layout_code":"open_field"}`
	first := ""

	t.Run("first use needs a layout", func(t *testing.T) {
		before := jwrState(t, b)
		if _, err := ensure(jwrZoneA, `{}`); err == nil {
			t.Fatal("created a plot without a layout")
		}
		if after := jwrState(t, b); after != before {
			t.Fatalf("state = %s, was %s", after, before)
		}
	})

	t.Run("first use creates a plot named after the zone", func(t *testing.T) {
		id, err := ensure(jwrZoneA, layout)
		if err != nil {
			t.Fatal(err)
		}
		first = id
		if got := code(t, id); got != "ile-nord-no2" {
			t.Fatalf("plot code = %q", got)
		}
		if events := jwrEvents(t, b, id); events != "JOURNAL_PLOT JOURNAL_PLOT_UPSERTED 1" {
			t.Fatalf("events = %q", events)
		}
	})

	t.Run("later use returns the same plot", func(t *testing.T) {
		before := jwrState(t, b)
		id, err := ensure(jwrZoneA, `{}`)
		if err != nil || id != first {
			t.Fatalf("ensure = %q %v, want %q", id, err, first)
		}
		if after := jwrState(t, b); after != before {
			t.Fatalf("state = %s, was %s", after, before)
		}
	})

	t.Run("a taken code gets the zone suffix", func(t *testing.T) {
		id, err := ensure(jwrZoneB, layout)
		if err != nil {
			t.Fatal(err)
		}
		if got := code(t, id); got != "ile-nord-no2-22222222" {
			t.Fatalf("plot code = %q", got)
		}
	})

	t.Run("a name without latin letters uses the zone prefix", func(t *testing.T) {
		id, err := ensure(jwrZoneC, layout)
		if err != nil {
			t.Fatal(err)
		}
		if got := code(t, id); got != "zone-33333333" {
			t.Fatalf("plot code = %q", got)
		}
	})
}
