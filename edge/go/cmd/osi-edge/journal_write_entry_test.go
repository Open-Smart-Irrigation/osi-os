package main

// Journal entry writes through the authenticated test seam, over a disposable
// copy of the seed database. Reads and exports use the existing routes.

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"osi-edge/internal/jsvalue"
)

const (
	// Both entry readback and outbox emission validate every *_uuid field.
	jweTestOwner    = "f1000000-0000-4000-8000-000000000001"
	jweTestDelegate = "f1000000-0000-4000-8000-000000000002"
	jweTestStranger = "f1000000-0000-4000-8000-000000000003"
	jweTestZone     = "a1000000-0000-4000-8000-000000000001"
	jweTestPlotA    = "b1000000-0000-4000-8000-000000000001" // has a crop hint
	jweTestPlotB    = "b1000000-0000-4000-8000-000000000002" // no crop anywhere
	jweTestPlotC    = "b1000000-0000-4000-8000-000000000003" // has a crop hint
	jweTestEntry1   = "e1000000-0000-4000-8000-000000000001"
	jweTestEntry2   = "e1000000-0000-4000-8000-000000000002"
	jweTestEntry3   = "e1000000-0000-4000-8000-000000000003"
	jweTestEntry4   = "e1000000-0000-4000-8000-000000000004"
	jweTestCrop     = "agroscope.crop.barley_spring"
	jweTestGateway  = "0016C001F1000001"
	jweTestEntries  = "/api/journal/entries"
	jweTestDepth    = `{"attribute_code":"attr.irrigation_depth","value":10,"unit_code":"unit.mm_water"}`
	jweTestCropSeed = `{"attribute_code":"attr.crop","value":"` + jweTestCrop + `"}`
)

type jweEnv struct {
	t      *testing.T
	b      *backend
	scoped bool
	token  string
}

// jweTestEnv is one zone with three plots owned by farmer, a delegate assigned
// to the zone and its plots, and a stranger with no assignment.
func jweTestEnv(t *testing.T, mode string) *jweEnv {
	t.Helper()
	t.Setenv("DEVICE_EUI", jweTestGateway)
	t.Setenv("DEVICE_EUI_CONFIDENCE", "authoritative")
	statements := []string{
		`UPDATE users SET user_uuid='` + jweTestOwner + `' WHERE id=1`,
		`INSERT INTO users(id,username,password_hash,created_at,role,user_uuid) VALUES(2,'delegate','synthetic-unused','2026-01-01T00:00:00.000Z','researcher','` + jweTestDelegate + `')`,
		`INSERT INTO users(id,username,password_hash,created_at,role,user_uuid) VALUES(3,'stranger','synthetic-unused','2026-01-01T00:00:00.000Z','researcher','` + jweTestStranger + `')`,
		`INSERT INTO irrigation_zones(id,name,user_id,timezone,zone_uuid,gateway_device_eui) VALUES(11,'Block A',1,'Europe/Zurich','` + jweTestZone + `','` + jweTestGateway + `')`,
		`INSERT INTO user_zone_assignments(assignment_uuid,user_uuid,zone_uuid,created_at) VALUES('assign-zone','` + jweTestDelegate + `','` + jweTestZone + `','2026-01-01T00:00:00.000Z')`,
	}
	for i, plot := range []struct{ uuid, hint string }{{jweTestPlotA, "'barley'"}, {jweTestPlotB, "NULL"}, {jweTestPlotC, "'barley'"}} {
		statements = append(statements,
			fmt.Sprintf(`INSERT INTO journal_plots(plot_uuid,plot_code,name,zone_uuid,crop_hint,gateway_device_eui,owner_user_uuid,created_at) VALUES('%s','plot-%d','Plot %d','%s',%s,'%s','`+jweTestOwner+`','2026-01-0%dT00:00:00.000Z')`,
				plot.uuid, i, i, jweTestZone, plot.hint, jweTestGateway, i+1),
			fmt.Sprintf(`INSERT INTO user_plot_assignments(assignment_uuid,user_uuid,plot_uuid,created_at) VALUES('assign-plot-%d','`+jweTestDelegate+`','%s','2026-01-01T00:00:00.000Z')`,
				i, plot.uuid))
	}
	b := newHistoryWorkspacesBackend(t, mode, statements...)
	return &jweEnv{t: t, b: b, scoped: mode == "1", token: historySessionToken(t, 1, "farmer")}
}

// jweTestModes runs the scenario with scoped access off and on.
func jweTestModes(t *testing.T, run func(e *jweEnv)) {
	t.Helper()
	for _, mode := range []string{"0", "1"} {
		t.Run("scoped="+mode, func(t *testing.T) { run(jweTestEnv(t, mode)) })
	}
}

// jweTestBody is a farmer_quick open_field entry. An empty entry or plot is
// omitted and extra, when given, starts with a comma.
func jweTestBody(entry, plot, status string, base int, activity, start, values, extra string) string {
	if entry != "" {
		extra += `,"entry_uuid":"` + entry + `"`
	}
	if plot != "" {
		extra += `,"plot_uuid":"` + plot + `"`
	}
	return fmt.Sprintf(`{"status":"%s","base_sync_version":%d,"activity_code":"%s",`+
		`"template_code":"farmer_quick","template_version":9,"layout_code":"open_field","layout_version":11,`+
		`"occurred_start_local":"%s","values":[%s]%s}`, status, base, activity, start, values, extra)
}

func (e *jweEnv) send(method, path, token, body string, status int) jsvalue.Value {
	e.t.Helper()
	w := journalWriteRequest(e.t, e.b, method, path, token, body)
	if w.Code != status {
		e.t.Fatalf("%s %s = %d %.600s, want %d", method, path, w.Code, w.Body.String(), status)
	}
	out, err := jsvalue.Parse(w.Body.Bytes())
	if err != nil {
		e.t.Fatalf("%s %s response: %v: %.200q", method, path, err, w.Body.String())
	}
	return out
}

func (e *jweEnv) create(body string) jsvalue.Value {
	e.t.Helper()
	return e.send("POST", jweTestEntries, e.token, body, 201)
}

func (e *jweEnv) update(entry, body string) jsvalue.Value {
	e.t.Helper()
	return e.send("PUT", jweTestEntries+"/"+entry, e.token, body, 200)
}

func (e *jweEnv) void(entry string, base int, extra string, status int) jsvalue.Value {
	e.t.Helper()
	return e.send("POST", jweTestEntries+"/"+entry+"/void", e.token,
		fmt.Sprintf(`{"base_sync_version":%d,"reason":"entered twice"%s}`, base, extra), status)
}

func (e *jweEnv) refuse(method, path, body string, status int, code string) jsvalue.Value {
	e.t.Helper()
	out := e.send(method, path, e.token, body, status)
	jweTestText(e.t, out.Get("error"), code)
	return out
}

func jweTestText(t *testing.T, got jsvalue.Value, want string) {
	t.Helper()
	text := ""
	if got.Kind != jsvalue.Undefined {
		text = got.MustString()
	}
	if text != want {
		t.Fatalf("got %q, want %q", text, want)
	}
}

// one is the single text column of a query, "" for no row or NULL.
func (e *jweEnv) one(query string, args ...any) string {
	e.t.Helper()
	var out string
	err := e.b.db.QueryRowContext(context.Background(), "SELECT COALESCE(CAST(("+query+") AS TEXT),'')", args...).Scan(&out)
	if err != nil {
		e.t.Fatalf("query %q: %v", query, err)
	}
	return out
}

func (e *jweEnv) expect(want, query string, args ...any) {
	e.t.Helper()
	if got := e.one(query, args...); got != want {
		e.t.Fatalf("%s %v = %q, want %q", query, args, got, want)
	}
}

// events are the outbox rows of one aggregate key as op:version, in order.
func (e *jweEnv) events(key, want string) {
	e.t.Helper()
	e.expect(want, "SELECT group_concat(op||':'||sync_version,',') FROM "+
		"(SELECT op,sync_version FROM sync_outbox WHERE aggregate_key=? ORDER BY rowid)", key)
}

// untouched asserts that no journal write of any kind was persisted.
func (e *jweEnv) untouched() {
	e.t.Helper()
	e.expect("0|0|0|0", "SELECT (SELECT COUNT(*) FROM journal_entries)||'|'||"+
		"(SELECT COUNT(*) FROM journal_entry_values)||'|'||"+
		"(SELECT COUNT(*) FROM journal_crop_cycles)||'|'||"+
		"(SELECT COUNT(*) FROM sync_outbox WHERE aggregate_type IN ('JOURNAL_ENTRY','JOURNAL_CROP_CYCLE'))")
}

func (e *jweEnv) read(target, token, entry string, listed bool) {
	e.t.Helper()
	req := httptest.NewRequest("GET", target, nil)
	req.Header.Set("Authorization", token)
	w := httptest.NewRecorder()
	// Streaming exports require a writer with deadline and flush support.
	defer func() {
		if problem := recover(); problem != nil {
			if problem != http.ErrAbortHandler {
				panic(problem)
			}
			e.t.Fatalf("GET %s aborted after %d bytes", target, w.Body.Len())
		}
	}()
	serveJournalRead(e.b, &journalCSVWire{ResponseWriter: w}, req)
	if w.Code != 200 || strings.Contains(w.Body.String(), entry) != listed {
		e.t.Fatalf("GET %s = %d, listed %v wanted %v: %.400s", target, w.Code, !listed, listed, w.Body.String())
	}
}

const jweTestEvent = "JOURNAL_ENTRY_UPSERTED:"

func TestJournalWriteEntryFinalCorrectVoid(t *testing.T) {
	jweTestModes(t, func(e *jweEnv) {
		t := e.t
		body := jweTestBody(jweTestEntry1, jweTestPlotA, "final", 0, "irrigation", "2026-05-01T08:00", jweTestDepth, "")
		created := e.create(body)
		jweTestText(t, created.Get("entry_uuid"), jweTestEntry1)
		jweTestText(t, created.Get("sync_version"), "1")
		e.expect(created.Get("outbox_event_uuid").MustString(),
			"SELECT event_uuid FROM sync_outbox WHERE aggregate_key=?", jweTestEntry1)
		e.expect("final|"+jweTestOwner+"|"+jweTestOwner+"|barley|2026-05-01T06:00:00.000Z|120|Europe/Zurich|"+jweTestZone,
			"SELECT status||'|'||owner_user_uuid||'|'||author_principal_uuid||'|'||season_crop||'|'||occurred_start||'|'||"+
				"occurred_utc_offset_minutes||'|'||occurred_timezone||'|'||zone_uuid FROM journal_entries WHERE entry_uuid=?", jweTestEntry1)
		e.expect("attr.irrigation_depth|10.0|unit.mm_water", "SELECT attribute_code||'|'||value_num||'|'||unit_code "+
			"FROM journal_entry_values WHERE entry_uuid=?", jweTestEntry1)
		const contextQuery = "SELECT context_json FROM journal_entries WHERE entry_uuid=?"
		generated := e.one(contextQuery, jweTestEntry1)
		if !strings.Contains(generated, `"generator_name":"osi-journal-context"`) || !strings.Contains(generated, jweTestPlotA) {
			t.Fatalf("generated context = %.300q", generated)
		}
		e.events(jweTestEntry1, jweTestEvent+"1")
		e.read(jweTestEntries, e.token, jweTestEntry1, true)
		e.read("/api/journal/export.csv", e.token, jweTestEntry1, true)
		e.read("/api/journal/export.json", e.token, jweTestEntry1, true)
		e.read(jweTestEntries, historySessionToken(t, 3, "stranger"), jweTestEntry1, e.scoped) // W2 scopes writes. Enabled accounts read gateway-wide in scoped mode.
		e.refuse("POST", jweTestEntries, body, 409, "already_exists")

		changed := strings.Replace(jweTestDepth, `"value":10`, `"value":12`, 1)
		corrected := e.update(jweTestEntry1,
			jweTestBody(jweTestEntry1, jweTestPlotA, "final", 1, "irrigation", "2026-05-01T08:00", changed, ""))
		jweTestText(t, corrected.Get("sync_version"), "2")
		e.expect("12.0", "SELECT value_num FROM journal_entry_values WHERE entry_uuid=?", jweTestEntry1)
		// Same plot and time: the captured context is kept.
		e.expect(generated, contextQuery, jweTestEntry1)

		moved := jweTestBody(jweTestEntry1, jweTestPlotA, "final", 2, "irrigation", "2026-05-01T09:00", changed, "")
		jweTestText(t, e.update(jweTestEntry1, moved).Get("sync_version"), "3")
		if e.one(contextQuery, jweTestEntry1) == generated {
			t.Fatal("a moved entry kept its old context")
		}
		e.refuse("PUT", jweTestEntries+"/"+jweTestEntry1, moved, 409, "stale_version")
		e.refuse("PUT", jweTestEntries+"/"+jweTestEntry1,
			jweTestBody(jweTestEntry1, jweTestPlotA, "final", 3, "general_observation", "2026-05-01T09:00", "", ""),
			422, "validation_failed")

		voided := e.void(jweTestEntry1, 3, "", 200)
		jweTestText(t, voided.Get("sync_version"), "4")
		e.expect("voided|entered twice|"+jweTestOwner,
			"SELECT status||'|'||void_reason||'|'||voided_by_principal_uuid FROM journal_entries WHERE entry_uuid=?", jweTestEntry1)
		e.events(jweTestEntry1, jweTestEvent+"1,"+jweTestEvent+"2,"+jweTestEvent+"3,JOURNAL_ENTRY_VOIDED:4")
		e.read(jweTestEntries, e.token, jweTestEntry1, false)
		e.read(jweTestEntries+"?status=voided", e.token, jweTestEntry1, true)
		jweTestText(t, e.void(jweTestEntry1, 4, "", 409).Get("error"), "invalid_state")

		// A zone UUID alone resolves to the zone's first plot.
		e.create(jweTestBody(jweTestEntry2, "", "final", 0, "irrigation", "2026-05-02T08:00", jweTestDepth,
			`,"zone_uuid":"`+jweTestZone+`"`))
		e.expect(jweTestPlotA, "SELECT plot_uuid FROM journal_entries WHERE entry_uuid=?", jweTestEntry2)
	})
}

func TestJournalWriteEntryDraftLifecycle(t *testing.T) {
	jweTestModes(t, func(e *jweEnv) {
		t := e.t
		draft := func(status, start string) string {
			return jweTestBody(jweTestEntry1, jweTestPlotA, status, 0, "irrigation", start, jweTestDepth, "")
		}
		saved := e.create(draft("draft", "2026-05-01T08:00"))
		jweTestText(t, saved.Get("sync_version"), "0")
		const row = "SELECT status||'|'||sync_version||'|'||occurred_start||'|'||COALESCE(context_json,'none') " +
			"FROM journal_entries WHERE entry_uuid=?"
		e.expect("draft|0|2026-05-01T06:00:00.000Z|none", row, jweTestEntry1)
		e.events(jweTestEntry1, "")
		e.read(jweTestEntries+"?status=draft", e.token, jweTestEntry1, true)
		e.read(jweTestEntries, e.token, jweTestEntry1, false)

		e.update(jweTestEntry1, draft("draft", "2026-05-01T10:00"))
		e.expect("draft|0|2026-05-01T08:00:00.000Z|none", row, jweTestEntry1)
		e.events(jweTestEntry1, "")

		jweTestText(t, e.update(jweTestEntry1, draft("final", "2026-05-01T10:00")).Get("sync_version"), "1")
		e.expect("final|1", "SELECT status||'|'||sync_version FROM journal_entries WHERE entry_uuid=?", jweTestEntry1)
		e.events(jweTestEntry1, jweTestEvent+"1")
		e.refuse("PUT", jweTestEntries+"/"+jweTestEntry1, `{"discard":true}`, 409, "invalid_state")

		e.create(jweTestBody(jweTestEntry2, jweTestPlotA, "draft", 0, "irrigation", "2026-05-03T08:00", jweTestDepth, ""))
		const discard = `{"discard":true}`
		jweTestText(t, e.update(jweTestEntry2, discard).Get("discarded"), "true")
		if e.scoped {
			// Scoped access requires a surviving entry before discardDraft runs.
			e.refuse("PUT", jweTestEntries+"/"+jweTestEntry2, discard, 404, "not_found")
		} else {
			jweTestText(t, e.update(jweTestEntry2, discard).Get("discarded"), "true")
		}
		e.expect("0|0", "SELECT (SELECT COUNT(*) FROM journal_entries WHERE entry_uuid=?1)||'|'||"+
			"(SELECT COUNT(*) FROM journal_entry_values WHERE entry_uuid=?1)", jweTestEntry2)
		e.events(jweTestEntry2, "")
	})
}

func TestJournalWriteEntryCropCycle(t *testing.T) {
	jweTestModes(t, func(e *jweEnv) {
		t := e.t
		entry := func(id, activity, start, values string) string {
			return jweTestBody(id, jweTestPlotB, "final", 0, activity, start, values, "")
		}
		observation := entry(jweTestEntry2, "general_observation", "2026-05-02T08:00", "")
		e.refuse("POST", jweTestEntries, observation, 422, "season_required")
		e.untouched()

		e.create(entry(jweTestEntry1, "seeding", "2026-05-01T08:00", jweTestCropSeed))
		cycle := e.one("SELECT cycle_uuid FROM journal_crop_cycles WHERE opened_by_entry_uuid=?", jweTestEntry1)
		if cycle == "" {
			t.Fatal("seeding opened no crop cycle")
		}
		e.create(observation)
		const season = "SELECT COALESCE(season_crop,'none')||'|'||sync_version FROM journal_entries WHERE entry_uuid=?"
		e.expect("none|1", season, jweTestEntry2)

		e.create(entry(jweTestEntry3, "harvest", "2026-05-03T08:00", ""))
		const membership = "SELECT COALESCE(ends_on,'open')||'|'||COALESCE(close_reason,'none') " +
			"FROM journal_crop_cycle_plots WHERE cycle_uuid=?"
		e.expect("2026-05-03|harvest", membership, cycle)
		e.expect(jweTestCrop+"|2", season, jweTestEntry2)
		e.expect(jweTestCrop+"|2", season, jweTestEntry1)

		refused := e.void(jweTestEntry1, 2, "", 409)
		jweTestText(t, refused.Get("error"), "cycle_has_dependents")
		e.expect("final|2", "SELECT status||'|'||sync_version FROM journal_entries WHERE entry_uuid=?", jweTestEntry1)

		e.void(jweTestEntry3, 1, "", 200)
		e.expect("open|none", membership, cycle)
		e.expect("none|3", season, jweTestEntry2)

		jweTestText(t, e.void(jweTestEntry1, 3, "", 409).Get("error"), "cycle_has_dependents")
		e.void(jweTestEntry1, 3, `,"cascade_ack":true`, 200)
		e.expect("1", "SELECT deleted_at IS NOT NULL FROM journal_crop_cycles WHERE cycle_uuid=?", cycle)
		e.events(cycle, "JOURNAL_CROP_CYCLE_UPSERTED:1,JOURNAL_CROP_CYCLE_UPSERTED:2,"+
			"JOURNAL_CROP_CYCLE_UPSERTED:3,JOURNAL_CROP_CYCLE_UPSERTED:4")
		e.events(jweTestEntry1, jweTestEvent+"1,"+jweTestEvent+"2,"+jweTestEvent+"3,JOURNAL_ENTRY_VOIDED:4")
	})
}

func TestJournalWriteEntryDuplicateGuard(t *testing.T) {
	jweTestModes(t, func(e *jweEnv) {
		t := e.t
		entry := func(id, start, extra string) string {
			return jweTestBody(id, jweTestPlotA, "final", 0, "irrigation", start, jweTestDepth, extra)
		}
		e.create(entry(jweTestEntry1, "2026-05-01T08:00", ""))
		second := entry(jweTestEntry2, "2026-05-01T08:30", "")
		refused := e.refuse("POST", jweTestEntries, second, 409, "duplicate_candidate")
		jweTestText(t, refused.Get("details").Get("duplicateCandidate").Get("entryUuid"), jweTestEntry1)
		e.expect("1", "SELECT COUNT(*) FROM journal_entries")
		e.create(entry(jweTestEntry2, "2026-05-01T08:30", `,"duplicate_guard_ack_entry_uuid":"`+jweTestEntry1+`"`))
		e.events(jweTestEntry2, jweTestEvent+"1")
	})
}

// jweTestBatch is one irrigation recorded on plots A and C.
func jweTestBatch(note string) string {
	return jweTestBody("", "", "final", 0, "irrigation", "2026-05-01T08:00", jweTestDepth,
		`,"note":"`+note+`","members":[{"plot_uuid":"`+jweTestPlotA+`","entry_uuid":"`+jweTestEntry1+`"},`+
			`{"plot_uuid":"`+jweTestPlotC+`","entry_uuid":"`+jweTestEntry2+`"}]`)
}

func TestJournalWriteEntryBatch(t *testing.T) {
	jweTestModes(t, func(e *jweEnv) {
		t := e.t
		first := e.create(jweTestBatch("north blocks"))
		batch := first.Get("batch_uuid").MustString()
		if len(first.Get("entries").List) != 2 {
			t.Fatalf("batch entries = %d", len(first.Get("entries").List))
		}
		e.expect("2|1", "SELECT COUNT(*)||'|'||COUNT(DISTINCT batch_uuid) FROM journal_entries WHERE batch_uuid=?", batch)

		retry := e.create(jweTestBatch("north blocks"))
		jweTestText(t, retry.Get("batch_uuid"), batch)
		for i, member := range retry.Get("entries").List {
			original := first.Get("entries").List[i]
			for _, field := range []string{"plot_uuid", "entry_uuid", "sync_version", "outbox_event_uuid"} {
				jweTestText(t, member.Get(field), original.Get(field).MustString())
			}
		}
		e.refuse("POST", jweTestEntries, jweTestBatch("south blocks"), 409, "idempotency_conflict")
		e.expect("2", "SELECT COUNT(*) FROM journal_entries")
		e.events(jweTestEntry1, jweTestEvent+"1")
		e.events(jweTestEntry2, jweTestEvent+"1")
	})
}

func TestJournalWriteEntryRollback(t *testing.T) {
	jweTestModes(t, func(e *jweEnv) {
		t := e.t
		// failing aborts the outbox insert that matches when, for one request.
		failing := func(when, method, path, body string) {
			t.Helper()
			e.b.historyExec(t, "CREATE TRIGGER jwe_fail BEFORE INSERT ON sync_outbox WHEN "+when+
				" BEGIN SELECT RAISE(ABORT,'synthetic outbox failure'); END")
			e.send(method, path, e.token, body, 500)
			e.b.historyExec(t, "DROP TRIGGER jwe_fail")
		}
		single := jweTestBody(jweTestEntry3, jweTestPlotA, "final", 0, "irrigation", "2026-04-01T08:00", jweTestDepth, "")
		failing("NEW.aggregate_type='JOURNAL_ENTRY'", "POST", jweTestEntries, single)
		e.untouched()
		// The second member's failure takes the first member with it.
		failing("NEW.aggregate_key='"+jweTestEntry2+"'", "POST", jweTestEntries, jweTestBatch("north blocks"))
		e.untouched()
		seeding := jweTestBody(jweTestEntry4, jweTestPlotB, "final", 0, "seeding", "2026-04-02T08:00", jweTestCropSeed, "")
		failing("NEW.aggregate_type='JOURNAL_CROP_CYCLE'", "POST", jweTestEntries, seeding)
		e.untouched()

		e.create(single)
		const state = "SELECT e.status||'|'||e.sync_version||'|'||v.value_num FROM journal_entries AS e " +
			"JOIN journal_entry_values AS v ON v.entry_uuid=e.entry_uuid WHERE e.entry_uuid=?"
		changed := strings.Replace(jweTestDepth, `"value":10`, `"value":12`, 1)
		failing("NEW.aggregate_type='JOURNAL_ENTRY'", "PUT", jweTestEntries+"/"+jweTestEntry3,
			jweTestBody(jweTestEntry3, jweTestPlotA, "final", 1, "irrigation", "2026-04-01T08:00", changed, ""))
		e.expect("final|1|10.0", state, jweTestEntry3)
		failing("NEW.op='JOURNAL_ENTRY_VOIDED'", "POST", jweTestEntries+"/"+jweTestEntry3+"/void",
			`{"base_sync_version":1,"reason":"entered twice"}`)
		e.expect("final|1|10.0", state, jweTestEntry3)
		e.events(jweTestEntry3, jweTestEvent+"1")
	})
}

func TestJournalWriteEntryScopeAndOwnership(t *testing.T) {
	jweTestModes(t, func(e *jweEnv) {
		t := e.t
		body := jweTestBody(jweTestEntry1, jweTestPlotA, "final", 0, "irrigation", "2026-05-01T08:00", jweTestDepth, "")
		// denied sends a write that must be refused without saying which way.
		denied := func(token string) {
			t.Helper()
			w := journalWriteRequest(t, e.b, "POST", jweTestEntries, token, body)
			if w.Code != 403 && w.Code != 404 {
				t.Fatalf("outsider write = %d %.400s", w.Code, w.Body.String())
			}
			e.untouched()
		}
		denied(historySessionToken(t, 3, "stranger"))
		delegate := historySessionToken(t, 2, "delegate")
		if e.scoped {
			// The assignment lets the delegate write; the plot's owner owns the entry.
			e.send("POST", jweTestEntries, delegate, body, 201)
			e.expect(jweTestOwner+"|1|"+jweTestDelegate+"|delegate",
				"SELECT owner_user_uuid||'|'||user_id||'|'||author_principal_uuid||'|'||author_label "+
					"FROM journal_entries WHERE entry_uuid=?", jweTestEntry1)
			e.read(jweTestEntries, e.token, jweTestEntry1, true)
		} else {
			// Assignments mean nothing without scoped access.
			denied(delegate)
		}

		farmWide := `{"entry_uuid":"` + jweTestEntry2 + `","status":"final","base_sync_version":0,` +
			`"activity_code":"general_observation","template_code":"farmer_quick","template_version":9,` +
			`"layout_code":"farm_wide","layout_version":1,"occurred_timezone":"Europe/Zurich",` +
			`"occurred_start_local":"2026-05-04T08:00","values":[]}`
		if e.scoped {
			// farmer is a researcher on an unlinked gateway, so not the farm owner.
			e.refuse("POST", jweTestEntries, farmWide, 403, "forbidden")
			e.expect("0", "SELECT COUNT(*) FROM journal_entries WHERE entry_uuid=?", jweTestEntry2)
		} else {
			e.create(farmWide)
			e.expect("1", "SELECT plot_uuid IS NULL AND zone_uuid IS NULL AND context_json IS NULL "+
				"FROM journal_entries WHERE entry_uuid=?", jweTestEntry2)
		}
	})
}

func TestJournalWriteEntryRefusals(t *testing.T) {
	valid := jweTestBody(jweTestEntry1, jweTestPlotA, "final", 0, "irrigation", "2026-05-01T08:00", jweTestDepth, "")
	path := jweTestEntries + "/" + jweTestEntry1
	with := func(old, new string) string { return strings.Replace(valid, old, new, 1) }
	for _, tc := range []struct {
		name, method, path, body string
		status                   int
		code                     string
	}{
		{"status missing", "POST", jweTestEntries, with(`"status":"final",`, ""), 422, "status_required"},
		{"final base", "POST", jweTestEntries, with(`"base_sync_version":0`, `"base_sync_version":1`), 409, "stale_version"},
		{"plot list", "POST", jweTestEntries, with(`"values"`, `"plot_uuids":[],"values"`), 400, "invalid_batch"},
		{"path mismatch", "PUT", jweTestEntries + "/" + jweTestEntry2, valid, 400, "path_body_mismatch"},
		{"missing entry", "PUT", path, with(`"base_sync_version":0`, `"base_sync_version":1`), 404, "not_found"},
		{"unknown attribute", "POST", jweTestEntries, with("attr.irrigation_depth", "attr.no_such"), 422, "validation_failed"},
		{"below minimum", "POST", jweTestEntries, with(`"value":10`, `"value":-1`), 422, "validation_failed"},
		{"local time", "POST", jweTestEntries, with("2026-05-01T08:00", "2026-03-29T02:30"), 500, "internal_error"},
		{"unknown plot", "POST", jweTestEntries, with(jweTestPlotA, "b1000000-0000-4000-8000-0000000000ff"), 404, "not_found"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := jweTestEnv(t, "0")
			e.refuse(tc.method, tc.path, tc.body, tc.status, tc.code)
			e.untouched()
		})
	}
}
