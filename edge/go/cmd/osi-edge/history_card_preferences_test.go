package main

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// PUT .../preferences and POST .../opened of the zone and gateway history
// cards over a copy of the seed database with historyCardsSeed's synthetic
// rows. Expected bodies follow the History API Router's upsertPreference at
// 86d3e16c by reading; no Node-RED recording backs them.

var historyPreferenceStamps = regexp.MustCompile(`"(lastOpenedAt|updatedAt)":"\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d\.\d{3}Z"`)

func historyPreferenceTarget(card, action string) string {
	if card == historyCardsHub {
		return "/api/history/gateways/" + historyCardsGateway + "/cards/" + card + "/" + action
	}
	return "/api/history/zones/1/cards/" + card + "/" + action
}

func historyPreferenceRequest(b *backend, method, target, authorization, contentType, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, target, strings.NewReader(body))
	if body != "" {
		r.Header.Set("Content-Type", contentType)
	}
	if authorization != "" {
		r.Header.Set("Authorization", authorization)
	}
	w := httptest.NewRecorder()
	b.ServeHTTP(w, r)
	return w
}

// historyPreferenceChangeCount is the rows the backend's one connection has
// written since it opened, triggers included.
func historyPreferenceChangeCount(t *testing.T, b *backend) int {
	t.Helper()
	var count int
	if err := b.db.QueryRowContext(context.Background(), "SELECT total_changes()").Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

// historyPreferenceOK asserts a 200 with the router's headers that wrote
// exactly one row, and returns the body with its timestamps fixed.
func historyPreferenceOK(t *testing.T, b *backend, method, target string, userID float64, username, contentType, body string) string {
	t.Helper()
	before := historyPreferenceChangeCount(t, b)
	w := historyPreferenceRequest(b, method, target, historySessionToken(t, userID, username), contentType, body)
	if w.Code != 200 || !reflect.DeepEqual(w.Header(), historyContractHeaders) {
		t.Fatalf("%s %s %s: %d %s %v", method, target, body, w.Code, w.Body.String(), w.Header())
	}
	if written := historyPreferenceChangeCount(t, b) - before; written != 1 {
		t.Fatalf("%s %s wrote %d rows, want 1", method, target, written)
	}
	return historyPreferenceStamps.ReplaceAllString(w.Body.String(), `"$1":"T"`)
}

// historyPreferenceRows is every stored preference without its timestamps.
func historyPreferenceRows(t *testing.T, b *backend) []string {
	t.Helper()
	var joined string
	err := b.db.QueryRowContext(context.Background(), `SELECT COALESCE(group_concat(line, char(10)), '') FROM (
		SELECT user_id||'|'||quote(owner_user_uuid)||'|'||scope_type||'|'||quote(zone_id)||'|'||quote(gateway_eui)||'|'||
			card_id||'|'||pinned||'|'||quote(manual_order)||'|'||open_count||'|'||quote(last_view_mode)||'|'||hidden AS line
		FROM history_card_preferences ORDER BY user_id, card_id)`).Scan(&joined)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(joined, "\n")
}

func historyPreferenceText(t *testing.T, b *backend, query string) string {
	t.Helper()
	var text string
	if err := b.db.QueryRowContext(context.Background(), query).Scan(&text); err != nil {
		t.Fatal(err)
	}
	return text
}

func TestHistoryCardPreferenceReadBack(t *testing.T) {
	b, _ := newHistoryCardsBackend(t, "0")
	want := func(card, scope, fields string) string {
		return `{"cardId":"` + card + `","scope":"` + scope + `",` + fields + `,"updatedAt":"T"}`
	}
	check := func(method, card, action, body, scope, fields string) {
		t.Helper()
		got := historyPreferenceOK(t, b, method, historyPreferenceTarget(card, action), 1, "farmer", "application/json", body)
		if expected := want(card, scope, fields); got != expected {
			t.Fatalf("%s %s %s = %s\nwant %s", method, action, body, got, expected)
		}
	}

	// The first write of a card inserts its row; later ones keep what they omit.
	check("PUT", historyCardsDendro, "preferences", `{"pinned":true,"manualOrder":3,"hidden":"1","lastViewMode":" calendar "}`,
		"zone", `"pinned":true,"manualOrder":3,"openCount":0,"lastOpenedAt":null,"lastViewMode":"calendar","hidden":true`)
	check("PUT", historyCardsDendro, "preferences", `{"pinned":false}`,
		"zone", `"pinned":false,"manualOrder":3,"openCount":0,"lastOpenedAt":null,"lastViewMode":"calendar","hidden":true`)
	check("POST", historyCardsDendro, "opened", "",
		"zone", `"pinned":false,"manualOrder":3,"openCount":1,"lastOpenedAt":"T","lastViewMode":"calendar","hidden":true`)
	check("POST", historyCardsDendro, "opened", `{"lastViewMode":"line-chart"}`,
		"zone", `"pinned":false,"manualOrder":3,"openCount":2,"lastOpenedAt":"T","lastViewMode":"line-chart","hidden":true`)
	const lastOpened = `SELECT last_opened_at FROM history_card_preferences WHERE user_id=1 AND card_id='` + historyCardsDendro + `'`
	opened := historyPreferenceText(t, b, lastOpened)
	check("PUT", historyCardsDendro, "preferences", `{}`,
		"zone", `"pinned":false,"manualOrder":3,"openCount":2,"lastOpenedAt":"T","lastViewMode":"line-chart","hidden":true`)
	if now := historyPreferenceText(t, b, lastOpened); now != opened {
		t.Fatalf("a preference update moved last_opened_at from %s to %s", opened, now)
	}
	// An existing row counts on from what it holds. The pause makes it the
	// later open in the summary's ranking.
	time.Sleep(2 * time.Millisecond)
	check("POST", historyCardsSoil, "opened", `{}`,
		"zone", `"pinned":true,"manualOrder":2,"openCount":6,"lastOpenedAt":"T","lastViewMode":null,"hidden":false`)

	summary := historyCardsBody(t, b, "/api/history/zones/1/cards", 1, "farmer")
	for _, ordering := range []string{
		`"ordering":{"pinned":false,"score":3,"recentRank":2,"manualOrder":3,"criticalAlert":true}`,
		`"ordering":{"pinned":true,"score":6,"recentRank":1,"manualOrder":2,"criticalAlert":false}`,
	} {
		if !strings.Contains(summary, ordering) {
			t.Fatalf("summary lacks %s: %s", ordering, summary)
		}
	}

	// The gateway EUI is normalized before it keys the row.
	spelled := "/api/history/gateways/00-16-c0-01-f1-00-00-01/cards/" + historyCardsHub + "/opened"
	got := historyPreferenceOK(t, b, "POST", spelled, 1, "farmer", "", "")
	if expected := want(historyCardsHub, "gateway", `"pinned":false,"manualOrder":null,"openCount":1,"lastOpenedAt":"T","lastViewMode":null,"hidden":false`); got != expected {
		t.Fatalf("gateway opened = %s\nwant %s", got, expected)
	}
	check("PUT", historyCardsHub, "preferences", `{"pinned":1}`,
		"gateway", `"pinned":true,"manualOrder":null,"openCount":1,"lastOpenedAt":"T","lastViewMode":null,"hidden":false`)
	hub := historyCardsBody(t, b, "/api/history/gateways/"+historyCardsGateway+"/cards", 1, "farmer")
	if ordering := `"ordering":{"pinned":true,"score":2,"recentRank":1,"manualOrder":null,"criticalAlert":true}`; !strings.Contains(hub, ordering) {
		t.Fatalf("gateway summary lacks %s: %s", ordering, hub)
	}
	stored := "1|'uuid-farmer'|gateway|NULL|'0016C001F1000001'|" + historyCardsHub + "|1|NULL|1|NULL|0"
	if rows := historyPreferenceRows(t, b); !slices.Contains(rows, stored) {
		t.Fatalf("rows = %q, want %q", rows, stored)
	}
}

func TestHistoryCardPreferenceFieldRules(t *testing.T) {
	b, _ := newHistoryCardsBackend(t, "0")
	preferences := historyPreferenceTarget(historyCardsEnvironment, "preferences")
	const stored = `SELECT quote(last_view_mode) FROM history_card_preferences WHERE user_id=1 AND card_id='` + historyCardsEnvironment + `'`
	check := func(method, target, contentType, body, fields, view string) {
		t.Helper()
		want := `{"cardId":"` + historyCardsEnvironment + `","scope":"zone",` + fields + `,"updatedAt":"T"}`
		if got := historyPreferenceOK(t, b, method, target, 1, "farmer", contentType, body); got != want {
			t.Fatalf("%s %s = %s\nwant %s", method, body, got, want)
		}
		if got := historyPreferenceText(t, b, stored); got != view {
			t.Fatalf("%s %s stored view %s, want %s", method, body, got, view)
		}
	}
	fields := func(pinned bool, order, view string) string {
		return `"pinned":` + strconv.FormatBool(pinned) + `,"manualOrder":` + order +
			`,"openCount":1,"lastOpenedAt":"T","lastViewMode":` + view + `,"hidden":false`
	}
	put := func(body, want, view string) {
		t.Helper()
		check("PUT", preferences, "application/json", body, want, view)
	}

	put(`{"manual_order":"7","last_view_mode":"calendar"}`, fields(false, "7", `"calendar"`), "'calendar'")
	put(`{"manualOrder":4,"manual_order":9,"lastViewMode":"daily-min-max","last_view_mode":"calendar"}`,
		fields(false, "4", `"daily-min-max"`), "'daily-min-max'")
	put(`{"manualOrder":null,"manual_order":9,"lastViewMode":""}`, fields(false, "null", "null"), "NULL")
	put(`{"manualOrder":2}`, fields(false, "2", "null"), "NULL")
	put(`{"manualOrder":"abc"}`, fields(false, "null", "null"), "NULL")
	put(`{"pinned":true,"lastViewMode":"calendar"}`, fields(true, "null", `"calendar"`), "'calendar'")
	put(`{"pinned":"yes"}`, fields(false, "null", `"calendar"`), "'calendar'")
	// An array has none of the fields.
	put(`[true]`, fields(false, "null", `"calendar"`), "'calendar'")
	check("PUT", preferences, "application/x-www-form-urlencoded", "pinned=1&manualOrder=5",
		fields(true, "5", `"calendar"`), "'calendar'")

	// The advanced view is deferred: it is neither taken nor, once stored, replaced.
	put(`{"lastViewMode":"advanced"}`, fields(true, "5", `"calendar"`), "'calendar'")
	historyRun(t, b, `UPDATE history_card_preferences SET last_view_mode='advanced' WHERE user_id=1 AND card_id='`+historyCardsEnvironment+`'`)
	put(`{"pinned":false,"lastViewMode":"line-chart"}`, fields(false, "5", "null"), "'advanced'")
	put(`{"lastViewMode":null}`, fields(false, "5", "null"), "'advanced'")
	check("POST", historyPreferenceTarget(historyCardsEnvironment, "opened"), "application/json", `{"lastViewMode":"calendar"}`,
		`"pinned":false,"manualOrder":5,"openCount":2,"lastOpenedAt":"T","lastViewMode":null,"hidden":false`, "'advanced'")
}

// Two backends have their own connections, so only the transaction keeps one
// from counting over the other's read, the first insert included.
func TestHistoryCardPreferenceConcurrentOpens(t *testing.T) {
	first, path := newHistoryCardsBackend(t, "0")
	db, err := openDB(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	backends := []*backend{first, {db: db}}
	token := historySessionToken(t, 1, "farmer")
	const opens = 24
	counts := regexp.MustCompile(`"openCount":(\d+),`)
	for _, card := range []string{historyCardsDendro, historyCardsHub} {
		start := make(chan struct{})
		responses := make([]*httptest.ResponseRecorder, opens)
		var wait sync.WaitGroup
		for i := range responses {
			wait.Add(1)
			go func() {
				defer wait.Done()
				<-start
				responses[i] = historyPreferenceRequest(backends[i%2], http.MethodPost,
					historyPreferenceTarget(card, "opened"), token, "", "")
			}()
		}
		close(start)
		wait.Wait()
		var got []int
		for _, w := range responses {
			match := counts.FindStringSubmatch(w.Body.String())
			if w.Code != 200 || match == nil {
				t.Fatalf("%s: %d %s", card, w.Code, w.Body.String())
			}
			count, err := strconv.Atoi(match[1])
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, count)
		}
		slices.Sort(got)
		for i, count := range got {
			if count != i+1 {
				t.Fatalf("%s: open counts = %v", card, got)
			}
		}
		stored := historyPreferenceText(t, first, `SELECT count(*)||'|'||sum(open_count) FROM history_card_preferences WHERE user_id=1 AND card_id='`+card+`'`)
		if stored != "1|"+strconv.Itoa(opens) {
			t.Fatalf("%s: rows|opens = %s", card, stored)
		}
	}
}

var historyPreferenceActions = []struct{ method, action string }{
	{http.MethodPut, "preferences"},
	{http.MethodPost, "opened"},
}

func TestHistoryCardPreferenceRefusalsWriteNothing(t *testing.T) {
	b, path := newHistoryCardsBackend(t, "0")
	farmer := historySessionToken(t, 1, "farmer")
	second := historySessionToken(t, 2, "second")
	boss := historySessionToken(t, 3, "boss")
	const (
		zone         = "/api/history/zones/1/cards/" + historyCardsSoil + "/"
		gateway      = "/api/history/gateways/" + historyCardsGateway + "/cards/" + historyCardsHub + "/"
		noZone       = `{"error":"Zone not found or access denied"}`
		noCard       = `{"error":"History card not found"}`
		noConversion = `{"error":"Cannot convert object to primitive value"}`
	)
	before := historyCardsFiles(t, path)
	for _, request := range historyPreferenceActions {
		for _, example := range []struct {
			target, authorization, body string
			status                      int
			want                        string
		}{
			{zone, "", "", 401, historyErrorUnauthorized},
			{gateway, "Bearer a.b", "", 401, historyErrorInvalidToken},
			{zone, second, "", 404, noZone},
			{"/api/history/zones/2/cards/zone-two:soil:root-zone/", farmer, "", 404, noZone},
			{"/api/history/zones/3/cards/zone-gone:soil:root-zone/", farmer, "", 404, noZone},
			{"/api/history/zones/abc/cards/" + historyCardsSoil + "/", farmer, "", 400, `{"error":"Invalid zone ID"}`},
			{"/api/history/gateways/nope/cards/" + historyCardsHub + "/", farmer, "", 400, `{"error":"Invalid gateway EUI"}`},
			{gateway, boss, "", 404, `{"error":"Gateway not found or access denied"}`},
			{"/api/history/zones/1/cards/zone-one:soil:elsewhere/", farmer, "", 404, noCard},
			{"/api/history/zones/1/cards/" + historyCardsHub + "/", farmer, "", 404, noCard},
			{zone, farmer, `{"pinned":true,"manualOrder":{"valueOf":1,"toString":1}}`, 500, noConversion},
			{gateway, farmer, `{"lastViewMode":{"valueOf":1,"toString":1}}`, 500, noConversion},
		} {
			historyCheck(t, historyPreferenceRequest(b, request.method, example.target+request.action,
				example.authorization, "application/json", example.body), example.status, example.want)
		}
		// The router compares the path exactly; Express mounts more loosely.
		for _, target := range []string{zone + request.action + "/", "/api/history/Zones/1/cards/" + historyCardsSoil + "/" + request.action} {
			historyCheck(t, historyPreferenceRequest(b, request.method, target, farmer, "", ""), 404, historyErrorNotFound)
		}
	}
	if !bytes.Equal(before, historyCardsFiles(t, path)) {
		t.Fatal("a refused request changed the database")
	}
}

func TestHistoryCardPreferenceUserAndScopeIsolation(t *testing.T) {
	b, path := newHistoryCardsBackend(t, "1")
	seeded := historyPreferenceRows(t, b)
	before := historyCardsFiles(t, path)
	for _, request := range historyPreferenceActions {
		for _, example := range []struct {
			card     string
			userID   float64
			username string
			status   int
			want     string
		}{
			{historyCardsHub, 1, "farmer", 403, `{"error":"insufficient role"}`},
			{historyCardsSoil, 1, "ghost", 403, `{"error":"forbidden"}`},
			{historyCardsHub, 3, "ghost", 403, `{"error":"forbidden"}`},
		} {
			historyCheck(t, historyPreferenceRequest(b, request.method, historyPreferenceTarget(example.card, request.action),
				historySessionToken(t, example.userID, example.username), "", ""), example.status, example.want)
		}
		// The sign-in gate refuses a disabled account before the route.
		w := historyPreferenceRequest(b, request.method, historyPreferenceTarget(historyCardsHub, request.action),
			historySessionToken(t, 4, "gone"), "", "")
		if w.Code != 401 || w.Body.String() != `{"message":"Unauthorized"}` {
			t.Fatalf("disabled account = %d %s", w.Code, w.Body.String())
		}
	}
	if !bytes.Equal(before, historyCardsFiles(t, path)) {
		t.Fatal("a refused request changed the database")
	}

	// Zone access is account-wide, but each account writes its own row.
	historyPreferenceOK(t, b, "PUT", historyPreferenceTarget(historyCardsEnvironment, "preferences"), 2, "second",
		"application/json", `{"pinned":true}`)
	historyPreferenceOK(t, b, "POST", historyPreferenceTarget(historyCardsSoil, "opened"), 2, "second", "", "")
	historyPreferenceOK(t, b, "POST", historyPreferenceTarget(historyCardsHub, "opened"), 3, "boss", "", "")
	want := []string{
		seeded[0],
		seeded[1],
		"2|'uuid-second'|zone|1|NULL|" + historyCardsEnvironment + "|1|NULL|0|NULL|0",
		"2|'uuid-second'|zone|1|NULL|" + historyCardsSoil + "|0|9|100|NULL|0",
		"3|'uuid-boss'|gateway|NULL|'0016C001F1000001'|" + historyCardsHub + "|0|NULL|1|NULL|0",
	}
	if got := historyPreferenceRows(t, b); !slices.Equal(got, want) {
		t.Fatalf("rows = %q\nwant %q", got, want)
	}
}

// Refuse writes on the fixture connection without changing the schema.
func TestHistoryCardPreferenceDatabaseError(t *testing.T) {
	b, path := newHistoryCardsBackend(t, "0", "PRAGMA query_only = ON")
	before := historyCardsFiles(t, path)
	for _, request := range historyPreferenceActions {
		historyCheck(t, historyPreferenceRequest(b, request.method, historyPreferenceTarget(historyCardsSoil, request.action),
			historySessionToken(t, 1, "farmer"), "", ""), 500, `{"error":"SQLITE_READONLY: attempt to write a readonly database"}`)
	}
	if !bytes.Equal(before, historyCardsFiles(t, path)) {
		t.Fatal("a failed request changed the database")
	}
}
