package main

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"net/http"
	"strings"
	"testing"
	"time"

	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

// Session freshness (#876, refs #520), as scripts/test-sign-in-step-gate.js
// checks it at the reference: the gate refuses a token issued before the
// account's users.updated_at, and the password writers stamp their write time.

const freshnessGrower = `INSERT INTO users(id,username,password_hash,created_at,role,user_uuid,disabled_at)
	VALUES(2,'grower','synthetic-unused','2026-01-01T00:00:00.000Z','researcher','owner-b-account','2026-01-02T00:00:00.000Z')`

// freshnessToken signs claims for an account; iat is raw JSON text.
func freshnessToken(id int, username, iat, extra string) string {
	return historySignedToken(fmt.Sprintf(`{"userId":%d,"username":%q,"iat":%s,"exp":4102444800000%s}`, id, username, iat, extra))
}

func freshnessAt(ms int64) string { return fmt.Sprint(ms) }

// captureFreshnessLog records the log for one test and forgets earlier
// warnings, as a fresh settings.js load does.
func captureFreshnessLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var out bytes.Buffer
	writer, flags := log.Writer(), log.Flags()
	log.SetOutput(&out)
	log.SetFlags(0)
	freshnessWarned.Clear()
	t.Cleanup(func() {
		log.SetOutput(writer)
		log.SetFlags(flags)
		freshnessWarned.Clear()
	})
	return &out
}

func freshnessWarnings(out *bytes.Buffer) []string {
	var lines []string
	for _, line := range strings.Split(out.String(), "\n") {
		if strings.HasPrefix(line, "[osi-sign-in] WARN ") {
			lines = append(lines, line)
		}
	}
	return lines
}

func TestSessionFreshnessNeedsNumericIat(t *testing.T) {
	t.Setenv("AUTH_TOKEN_SECRET", historyTestSecret)
	t.Setenv("JWT_SECRET", "")
	// A backend without a database answers 503 to any account read, so a 401
	// here comes before the read.
	b := &backend{}
	for _, iat := range []string{"", `,"iat":null`, `,"iat":""`, `,"iat":"1700000000000"`, `,"iat":0`, `,"iat":-0`,
		`,"iat":-1`, `,"iat":true`, `,"iat":false`, `,"iat":{}`, `,"iat":[1]`, `,"iat":1e999`, `,"iat":-1e999`} {
		for _, step := range []string{"", `,"mustChangePassword":true`} {
			token := historySignedToken(`{"userId":1,"username":"farmer","exp":4102444800000` + iat + step + `}`)
			checkGate(t, b, http.MethodGet, "/api/catalog", token, "", 401, unauthorizedResponse)
			checkGate(t, b, http.MethodGet, "/api/me", token, "", 401, unauthorizedResponse)
			// Public routes read no account and need no iat.
			checkGate(t, b, http.MethodPost, "/auth/login", token, "{}", 400, "")
		}
	}
	// Any positive finite number reaches the account read, a fraction too.
	for _, iat := range []string{"1", "0.5", freshnessAt(time.Now().UnixMilli())} {
		checkGate(t, b, http.MethodGet, "/api/catalog", freshnessToken(1, "farmer", iat, ""), "", 503, accountUnchecked)
	}
}

func TestParseUpdatedAtUTC(t *testing.T) {
	at := func(year, month, day, hour, minute, second, ms int) int64 {
		return time.Date(year, time.Month(month), day, hour, minute, second, ms*int(time.Millisecond), time.UTC).UnixMilli()
	}
	valid := map[string]int64{
		"2026-06-15 12:30:45":             at(2026, 6, 15, 12, 30, 45, 0),
		"2026-06-15T12:30:45Z":            at(2026, 6, 15, 12, 30, 45, 0),
		"2026-06-15T12:30:45.678Z":        at(2026, 6, 15, 12, 30, 45, 678),
		"2026-06-15T12:30:45.6Z":          at(2026, 6, 15, 12, 30, 45, 600),
		"2026-06-15T12:30:45.123456789Z":  at(2026, 6, 15, 12, 30, 45, 123),
		"2026-06-15 12:30:45.5":           at(2026, 6, 15, 12, 30, 45, 500),
		" \t2026-06-15 12:30:45\n":        at(2026, 6, 15, 12, 30, 45, 0),
		"\ufeff2026-06-15 12:30:45\u00a0": at(2026, 6, 15, 12, 30, 45, 0),
		"2024-02-29 00:00:00":             at(2024, 2, 29, 0, 0, 0, 0),
		"0100-01-01 00:00:00":             at(100, 1, 1, 0, 0, 0, 0),
		"9999-12-31T23:59:59.999Z":        at(9999, 12, 31, 23, 59, 59, 999),
	}
	for text, want := range valid {
		if got, ok := parseUpdatedAtUTC(text); !ok || got != want {
			t.Errorf("parseUpdatedAtUTC(%q) = %d, %v; want %d", text, got, ok, want)
		}
	}
	invalid := []any{
		nil, int64(1781526645000), float64(1781526645000), true, []byte("2026-06-15 12:30:45"),
		"", "not-a-timestamp", "2026-06-15", "2026-6-15 12:30:45", "2026-06-15  12:30:45",
		"2026-06-15T12:30:45", "2026-06-15 12:30:45Z", "2026-06-15T12:30:45z", "2026-06-15T12:30:45+00:00",
		"2026-06-15T12:30:45.Z", "2026-06-15T12:30:45.1234567890Z",
		"2026-02-30T00:00:00Z", "2023-02-29 00:00:00", "2026-13-01 00:00:00", "2026-00-10 00:00:00",
		"2026-06-00 00:00:00", "2026-06-15 24:00:00", "2026-06-15 12:60:00", "2026-06-15 12:30:60",
		"0099-06-15 12:30:45", "0000-01-01 00:00:00", "+02026-06-15 12:30:45",
		"\uff12\uff10\uff12\uff16-06-15 12:30:45", "2026-06-15 12:30:45\nx",
	}
	for _, value := range invalid {
		if got, ok := parseUpdatedAtUTC(value); ok {
			t.Errorf("parseUpdatedAtUTC(%#v) = %d, want unparseable", value, got)
		}
	}
}

func TestSessionFreshnessBoundary(t *testing.T) {
	for _, mode := range []string{"1", "0"} {
		t.Run("scoped="+mode, func(t *testing.T) {
			out := captureFreshnessLog(t)
			b := newHistoryWorkspacesBackend(t, mode)
			for stored, changed := range map[string]int64{
				"2026-06-15 12:30:45":      time.Date(2026, 6, 15, 12, 30, 45, 0, time.UTC).UnixMilli(),
				"2026-06-15T12:30:45.678Z": time.Date(2026, 6, 15, 12, 30, 45, 678*int(time.Millisecond), time.UTC).UnixMilli(),
			} {
				b.historyExec(t, "UPDATE users SET updated_at='"+stored+"' WHERE id=1")
				for _, path := range []string{"/api/me", "/api/catalog"} {
					checkGate(t, b, http.MethodGet, path, freshnessToken(1, "farmer", freshnessAt(changed-1), ""), "", 401, unauthorizedResponse)
					checkGate(t, b, http.MethodGet, path, freshnessToken(1, "farmer", freshnessAt(changed-1)+".5", ""), "", 401, unauthorizedResponse)
				}
				checkGate(t, b, http.MethodGet, "/api/me", freshnessToken(1, "farmer", freshnessAt(changed), ""), "", 200, "")
				checkGate(t, b, http.MethodGet, "/api/me", freshnessToken(1, "farmer", freshnessAt(changed+1), ""), "", 200, "")
				// A stale password-step token is refused even on /api/me.
				step := `,"mustChangePassword":true`
				checkGate(t, b, http.MethodGet, "/api/me", freshnessToken(1, "farmer", freshnessAt(changed-1), step), "", 401, unauthorizedResponse)
				checkGate(t, b, http.MethodGet, "/api/me", freshnessToken(1, "farmer", freshnessAt(changed), step), "", 200, "")
				checkGate(t, b, http.MethodGet, "/api/catalog", freshnessToken(1, "farmer", freshnessAt(changed), step), "", 403, passwordStepResponse)
			}
			if lines := freshnessWarnings(out); len(lines) != 0 {
				t.Fatalf("unexpected warnings %q", lines)
			}
		})
	}
}

func TestSessionFreshnessUnusableUpdatedAt(t *testing.T) {
	out := captureFreshnessLog(t)
	b := newHistoryWorkspacesBackend(t, "1", freshnessGrower)
	// iat 1 passes only when the freshness check is skipped.
	stale := freshnessToken(1, "farmer", "1", "")
	step := freshnessToken(1, "farmer", "1", `,"mustChangePassword":true`)
	for _, value := range []string{"NULL", "''", "'not-a-timestamp'", "'2026-06-15T12:30:45'", "'2026-02-30T00:00:00Z'",
		"x'323032362d30362d31352031323a33303a3435'", "1781526645000", "1781526645000.5"} {
		b.historyExec(t, "UPDATE users SET updated_at="+value+" WHERE id=1")
		checkGate(t, b, http.MethodGet, "/api/me", stale, "", 200, "")
		// The password step still applies.
		checkGate(t, b, http.MethodGet, "/api/catalog", step, "", 403, passwordStepResponse)
	}
	want := []string{"[osi-sign-in] WARN account 1 has missing or unparseable updated_at; skipping session freshness check"}
	if lines := freshnessWarnings(out); strings.Join(lines, "\n") != strings.Join(want, "\n") {
		t.Fatalf("warnings %q, want %q", lines, want)
	}
	signed := strings.Split(strings.TrimPrefix(stale, "Bearer "), ".")
	if text := out.String(); strings.Contains(text, historyTestSecret) || strings.Contains(text, signed[0]) || strings.Contains(text, signed[1]) {
		t.Fatal("the log names the token or the secret")
	}
	// disabled_at still applies, and a disabled account logs nothing.
	grower := freshnessToken(2, "grower", freshnessAt(time.Now().UnixMilli()), "")
	for _, value := range []string{"NULL", "'unparseable'"} {
		b.historyExec(t, "UPDATE users SET updated_at="+value+" WHERE id=2")
		checkGate(t, b, http.MethodGet, "/api/me", grower, "", 401, unauthorizedResponse)
	}
	if lines := freshnessWarnings(out); len(lines) != 1 {
		t.Fatalf("warnings %q", lines)
	}
}

func TestSessionFreshnessFutureUpdatedAt(t *testing.T) {
	for _, mode := range []string{"1", "0"} {
		t.Run("scoped="+mode, func(t *testing.T) {
			out := captureFreshnessLog(t)
			b := newHistoryWorkspacesBackend(t, mode, freshnessGrower)
			future := jsdate.ISOString(time.Now().Add(24 * time.Hour))
			b.historyExec(t, "UPDATE users SET updated_at='"+future+"' WHERE id IN (1,2)")
			now := time.Now().UnixMilli()
			checkGate(t, b, http.MethodGet, "/api/me", freshnessToken(1, "farmer", freshnessAt(now-60000), ""), "", 200, "")
			first := []string{"[osi-sign-in] WARN account 1 has future updated_at; skipping session freshness check"}
			if lines := freshnessWarnings(out); strings.Join(lines, "\n") != strings.Join(first, "\n") {
				t.Fatalf("warnings %q, want %q", lines, first)
			}
			// The other checks still apply.
			grower := freshnessToken(2, "grower", freshnessAt(now), "")
			checkGate(t, b, http.MethodGet, "/api/me", grower, "", 401, unauthorizedResponse)
			expired := historySignedToken(fmt.Sprintf(`{"userId":1,"username":"farmer","iat":%d,"exp":%d}`, now-2000, now-1000))
			checkGate(t, b, http.MethodGet, "/api/me", expired, "", 401, unauthorizedResponse)
			checkGate(t, b, http.MethodGet, "/api/me", historySignedToken(`{"userId":1,"username":"farmer","exp":4102444800000}`), "", 401, unauthorizedResponse)
			step := freshnessToken(1, "farmer", freshnessAt(now), `,"mustChangePassword":true`)
			checkGate(t, b, http.MethodGet, "/api/catalog", step, "", 403, passwordStepResponse)
			checkGate(t, b, http.MethodGet, "/api/me", step, "", 200, "")
			if lines := freshnessWarnings(out); len(lines) != 1 {
				t.Fatalf("warnings %q", lines)
			}
			// Another account gets its own warning.
			b.historyExec(t, "UPDATE users SET disabled_at=NULL WHERE id=2")
			checkGate(t, b, http.MethodGet, "/api/me", grower, "", 200, "")
			second := append(first, "[osi-sign-in] WARN account 2 has future updated_at; skipping session freshness check")
			if lines := freshnessWarnings(out); strings.Join(lines, "\n") != strings.Join(second, "\n") {
				t.Fatalf("warnings %q, want %q", lines, second)
			}
			// The check resumes once the value is in range, without a new warning.
			b.historyExec(t, "UPDATE users SET updated_at='"+jsdate.ISOString(time.UnixMilli(now-1000))+"' WHERE id=1")
			checkGate(t, b, http.MethodGet, "/api/me", freshnessToken(1, "farmer", freshnessAt(now-2000), ""), "", 401, unauthorizedResponse)
			checkGate(t, b, http.MethodGet, "/api/me", freshnessToken(1, "farmer", freshnessAt(now-1000), ""), "", 200, "")
			if lines := freshnessWarnings(out); len(lines) != 2 {
				t.Fatalf("warnings %q", lines)
			}
		})
	}
}

func TestSessionFreshnessOlderUsersTables(t *testing.T) {
	t.Run("before migration 0044, with updated_at", func(t *testing.T) {
		changed := time.Now().Add(-5 * time.Second)
		b := newHistoryWorkspacesBackend(t, "0", `PRAGMA foreign_keys=OFF;
DROP TABLE users;
CREATE TABLE users (id INTEGER PRIMARY KEY, username TEXT, updated_at TEXT);
INSERT INTO users VALUES (1,'farmer','`+jsdate.ISOString(changed)+`')`)
		ms := changed.UnixMilli()
		checkGate(t, b, http.MethodGet, "/api/catalog", freshnessToken(1, "farmer", freshnessAt(ms-1000), ""), "", 401, unauthorizedResponse)
		checkGate(t, b, http.MethodGet, "/api/catalog", freshnessToken(1, "farmer", freshnessAt(ms+1000), ""), "", 200, "")
		checkGate(t, b, http.MethodGet, "/api/catalog", freshnessToken(99, "farmer", freshnessAt(ms+1000), ""), "", 401, unauthorizedResponse)
	})
	t.Run("disabled_at without updated_at", func(t *testing.T) {
		out := captureFreshnessLog(t)
		b := newHistoryWorkspacesBackend(t, "0", `PRAGMA foreign_keys=OFF;
DROP TABLE users;
CREATE TABLE users (id INTEGER PRIMARY KEY, username TEXT, disabled_at TEXT);
INSERT INTO users VALUES (1,'farmer',NULL)`)
		checkGate(t, b, http.MethodGet, "/api/catalog", historySessionToken(t, 1, "farmer"), "", 503, accountUnchecked)
		if !strings.Contains(out.String(), "[osi-sign-in] ERROR account check failed: ") || !strings.Contains(out.String(), "no such column: updated_at") {
			t.Fatalf("log %q", out.String())
		}
	})
}

// A local reset stamps its write time, not the time its request started: a
// session issued in between, or after a cloud change that landed in between,
// ends when the reset commits (interleave (a) and (b) at the reference).
func TestSessionFreshnessAdminResetWriteTime(t *testing.T) {
	g := aaFixture(t)
	ctx := context.Background()
	start := timestamp()
	change := adminAccountChange{action: "password-reset", target: grantUser, now: start}
	if err := change.prepare(ctx, g.b.db, jsvalue.Obj(jsvalue.Property("password", jsvalue.Str("synthetic-later")))); err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Millisecond)
	mid := historySessionTokenAt(t, 2, "collab", time.Now().UnixMilli())
	g.request(t, "GET", "/api/me", mid, "", 200)
	time.Sleep(5 * time.Millisecond)
	// A cloud change lands before the local write; the cloud writes its own stamp.
	cloud := timestamp()
	g.b.historyExec(t, "UPDATE users SET updated_at='"+cloud+"' WHERE id=2")
	g.request(t, "GET", "/api/me", mid, "", 401)
	time.Sleep(5 * time.Millisecond)
	afterCloud := historySessionTokenAt(t, 2, "collab", time.Now().UnixMilli())
	g.request(t, "GET", "/api/me", afterCloud, "", 200)
	time.Sleep(5 * time.Millisecond)
	if err := g.b.db.withImmediateTx(ctx, func(tx *farmConn) error { return change.apply(ctx, tx) }); err != nil {
		t.Fatal(err)
	}
	g.request(t, "GET", "/api/me", afterCloud, "", 401)
	if stored := jwrDB(t, g.b, "SELECT updated_at FROM users WHERE id=2"); !(stored > cloud && cloud > start) {
		t.Fatalf("updated_at %s after cloud %s and start %s", stored, cloud, start)
	}
	fresh := g.request(t, "POST", "/auth/login", "", `{"username":"collab","password":"synthetic-later"}`, 200).Get("token").MustString()
	g.request(t, "GET", "/api/me", "Bearer "+fresh, "", 200)
}

// A cloud password reset or account update stamps its write time, not the time
// its delivery started, so a session issued while the delivery waited ends.
func TestSessionFreshnessCloudWriteTime(t *testing.T) {
	h := refreshRig(t)
	hash := "$2b$10$" + strings.Repeat("a", 53)
	for i, msg := range []string{
		dispatchMsg(1, "RESET_SCOPED_USER_PASSWORD", fmt.Sprintf(`"effect_key":"scoped_user_password:%s:1","user_uuid":%q,"password_hash":%q,"base_sync_version":1`, grantUser, grantUser, hash)),
		dispatchUser(2, 2, grantUser, "collab", "viewer", ""),
	} {
		start := time.Now()
		time.Sleep(5 * time.Millisecond)
		mid := historySessionTokenAt(t, 2, "collab", time.Now().UnixMilli())
		h.request(t, "GET", "/api/me", mid, "", 200)
		time.Sleep(5 * time.Millisecond)
		poll := h.poll(cycleAnswer(200, "["+msg+"]"))
		if err := h.b.dispatchCommands(t.Context(), poll, func() time.Time { return start }); err != nil {
			t.Fatal(err)
		}
		h.ackField(i+1, "result", "APPLIED")
		h.request(t, "GET", "/api/me", mid, "", 401)
		if stored := jwrDB(t, h.b, "SELECT updated_at FROM users WHERE id=2"); !(stored > jsdate.ISOString(start)) {
			t.Fatalf("command %d updated_at %s, delivery start %s", i+1, stored, jsdate.ISOString(start))
		}
		h.request(t, "GET", "/api/me", historySessionTokenAt(t, 2, "collab", time.Now().UnixMilli()), "", 200)
	}
}

// The sign-in rehash and the sign-in password change stamp users.updated_at
// with their write time; the pending-change marker keeps the request start.
func TestSessionFreshnessPasswordWriteTime(t *testing.T) {
	b := newHistoryWorkspacesBackend(t, "1")
	b.historyExec(t, "UPDATE users SET password_hash='legacy-plain-pass' WHERE id=1")
	ctx := context.Background()
	start := timestamp()
	time.Sleep(5 * time.Millisecond)
	mid := historySessionTokenAt(t, 1, "farmer", time.Now().UnixMilli())
	checkGate(t, b, http.MethodGet, "/api/me", mid, "", 200, "")
	time.Sleep(5 * time.Millisecond)
	user := account{id: 1, username: "farmer", passwordHash: "legacy-plain-pass"}
	if err := b.writePassword(ctx, user, jsvalue.Str("legacy-plain-pass"), start, false, true); err != nil {
		t.Fatal(err)
	}
	checkGate(t, b, http.MethodGet, "/api/me", mid, "", 401, unauthorizedResponse)
	if stored := jwrDB(t, b, "SELECT updated_at FROM users WHERE id=1"); !(stored > start) {
		t.Fatalf("rehash updated_at %s, request start %s", stored, start)
	}
	marker := jwrDB(t, b, "SELECT value||' '||updated_at FROM app_settings WHERE key=?", changeKey(1))
	if want := `{"since":"` + start + `"} ` + start; marker != want {
		t.Fatalf("marker %s, want %s", marker, want)
	}

	time.Sleep(5 * time.Millisecond)
	step := historySessionTokenAt(t, 1, "farmer", time.Now().UnixMilli())
	checkGate(t, b, http.MethodGet, "/api/me", step, "", 200, "")
	time.Sleep(5 * time.Millisecond)
	user.passwordHash = jwrDB(t, b, "SELECT password_hash FROM users WHERE id=1")
	if err := b.writePassword(ctx, user, jsvalue.Str("chosen-strong-pass"), start, true, false); err != nil {
		t.Fatal(err)
	}
	checkGate(t, b, http.MethodGet, "/api/me", step, "", 401, unauthorizedResponse)
	if got := jwrDB(t, b, "SELECT count(*) FROM app_settings WHERE key=?", changeKey(1)); got != "0" {
		t.Fatal("marker kept after the change")
	}
	checkGate(t, b, http.MethodGet, "/api/me", historySessionTokenAt(t, 1, "farmer", time.Now().UnixMilli()), "", 200, "")
}

// signInGate trims the Latin-1 token before splitting and compares the
// signature without a second trim. Stale "body.sig" and "body.sig.x" get the
// gate's 401; whitespace before a third segment falls through to the route, and
// every Go route verifier that ignores a third segment must still answer 401,
// never data.
func TestSessionFreshnessThirdSegmentWhitespace(t *testing.T) {
	const (
		zoneErr      = `{"error":"Invalid token"}`
		wmErr        = `{"message":"Invalid token","code":null,"field":null,"current_sync_version":null}`
		plainInvalid = `{"message":"Invalid token"}`
		meInvalid    = `{"error":"Unauthorized","message":"Invalid token"}`
	)
	changed := time.Date(2026, 6, 15, 12, 30, 45, 678*int(time.Millisecond), time.UTC)
	stored := jsdate.ISOString(changed)
	ms := changed.UnixMilli()
	stationPath := "/api/devices/" + membershipStation + "/zone-assignments"
	wmPath := "/api/devices/" + membershipSensor + "/watermark/calibration"

	for _, mode := range []string{"0", "1"} {
		t.Run("scoped="+mode, func(t *testing.T) {
			b := membershipBackend(t, mode,
				"UPDATE users SET updated_at='"+stored+"' WHERE id=1",
				`INSERT INTO watermark_calibrations(deveui,pullup_1_ohm,pulldown_1_ohm,series_fwd_1_ohm,series_rev_1_ohm,
					pullup_2_ohm,pulldown_2_ohm,series_fwd_2_ohm,series_rev_2_ohm,sync_version,updated_at)
					VALUES('`+membershipSensor+`',47000,46000,120,110,46800,47100,130,125,1,'2026-01-02T00:00:00.000Z')`)
			b.watermarkWrites = true

			stale := freshnessToken(1, "farmer", freshnessAt(ms-1), "")
			fresh := freshnessToken(1, "farmer", freshnessAt(ms), "")

			// Control: a fresh token (with or without a third segment) returns data.
			for _, tok := range []string{fresh, fresh + ".x"} {
				membershipExpect(t, membershipCall(b, http.MethodGet, stationPath, tok, ""), 200, "")
				membershipExpect(t, membershipCall(b, http.MethodGet, wmPath, tok, ""), 200, "")
			}

			wmWriteErr := wmErr
			if mode == "1" {
				wmWriteErr = plainInvalid
			}
			routes := []struct {
				name      string
				method    string
				path      string
				body      string
				routeBody string
			}{
				{"get-zone-assignments", http.MethodGet, stationPath, "", zoneErr},
				{"put-zone-assignments", http.MethodPut, stationPath, `{"zone_ids":[11]}`, zoneErr},
				{"get-watermark-calibration", http.MethodGet, wmPath, "", wmErr},
				{"put-watermark-calibration", http.MethodPut, wmPath, wmLocalBody(1), wmWriteErr},
				{"delete-watermark-calibration", http.MethodDelete, wmPath + "?expected_sync_version=1", "", wmWriteErr},
				{"get-me", http.MethodGet, "/api/me", "", meInvalid},
			}
			for _, rt := range routes {
				t.Run(rt.name, func(t *testing.T) {
					rawStale := strings.TrimPrefix(stale, "Bearer ")
					// Gate refuses stale 2-part, trailing-whitespace 2-part, leading-whitespace 3-part, and exact 3-part tokens.
					for _, auth := range []string{stale, stale + " ", stale + "\t", stale + "\xa0", stale + ".x", "Bearer  " + rawStale + ".x", "Bearer \t" + rawStale + ".x", "Bearer \xa0" + rawStale + ".x"} {
						w := membershipCall(b, rt.method, rt.path, auth, rt.body)
						membershipExpect(t, w, 401, unauthorizedResponse)
					}
					// Whitespace before a third segment misses the gate and must get the route's 401.
					for _, auth := range []string{stale + " .x", stale + "\t.x", stale + "\xa0.x"} {
						w := membershipCall(b, rt.method, rt.path, auth, rt.body)
						membershipExpect(t, w, 401, rt.routeBody)
					}
				})
			}

			// Refused write requests left both tables intact.
			membershipRead(t, b, "SELECT count(*) FROM weather_station_zones WHERE deveui='"+membershipStation+"'", "2")
			membershipRead(t, b, "SELECT sync_version FROM watermark_calibrations WHERE deveui='"+membershipSensor+"'", "1")
		})
	}
}
