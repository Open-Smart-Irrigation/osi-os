package main

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

const expiryClock = "2026-07-29T10:00:00.000Z"
const expiryEqual = `{"result":"EXPIRED","reason":"effect_expired","expiresAt":"2026-07-29T10:00:00.000Z","terminal":true}`
const expiryInvalid = `{"result":"REJECTED_PERMANENT","reason":"invalid_expires_at","expiresAt":null,"terminal":true}`

func checkCommandExpiry(t *testing.T, env jsvalue.Value, kind, clock string, loc *time.Location, want string) {
	t.Helper()
	before := rainJSON(env)
	zone := jsdate.ConfiguredProcessZone()
	jsdate.SetProcessZone(loc)
	defer jsdate.SetProcessZone(zone)
	got, err := valveCommandExpiry(env, kind, clock)
	if err != nil {
		t.Fatal(kind, before, err)
	}
	jwrWant(t, got, want)
	if rainJSON(env) != before {
		t.Fatal("modified envelope")
	}
}

func TestSyncCommandExpiryTypes(t *testing.T) {
	// Exercise every registry entry, including the inert UC512 classification.
	covered := map[string]bool{"SET_STREGA_TIMED_ACTION": true, "SET_STREGA_PARTIAL_OPENING": true, "SET_STREGA_FLUSHING": true, "OPEN_FOR_DURATION": true, "UC512_OPEN_FOR_DURATION": true, "VALVE_COMMAND": true}
	hits := 0
	for kind := range pendingRequiresDuration {
		want := "null"
		if covered[kind] {
			hits++
			want = expiryEqual
		}
		checkCommandExpiry(t, jwoTestParse(t, `{"expiresAt":"2026-07-29T10:00:00Z"}`), kind, expiryClock, time.UTC, want)
	}
	if hits != 6 {
		t.Fatal(hits)
	}
}

func TestSyncCommandExpiryStops(t *testing.T) {
	for _, kind := range []string{"CLOSE", "CANCEL_VALVE_ACTUATION", "UPSERT_DEVICE_FLAGS", "OPEN", "UNKNOWN"} {
		for _, raw := range []string{`{"expires_at":"2025-01-01T00:00:00Z"}`, `{"payload":{"expiresAt":"bad"}}`, `{"expiresAt":{"toString":null}}`} {
			checkCommandExpiry(t, jwoTestParse(t, raw), kind, "bad clock", time.UTC, "null")
		}
	}
}

func TestSyncCommandExpiryMissing(t *testing.T) {
	for _, raw := range []string{`{}`, `{"expiresAt":null,"expires_at":"  ","payload":{"expiresAt":"\u00a0","expires_at":""}}`, `{"payload":[{"expiresAt":"bad"}]}`, `{"payload":"bad","leaseExpiresAt":"2020-01-01T00:00:00Z"}`, `{"payload":null}`} {
		checkCommandExpiry(t, jwoTestParse(t, raw), "VALVE_COMMAND", "bad clock", time.UTC, "null")
	}
}

func TestSyncCommandExpiryAliases(t *testing.T) {
	for _, key := range []string{"expiresAt", "expires_at"} {
		field := fmt.Sprintf(`{%q:"  2026-07-29T10:00:00Z  "}`, key)
		for _, raw := range []string{field, `{"payload":` + field + `}`} {
			checkCommandExpiry(t, jwoTestParse(t, raw), "OPEN_FOR_DURATION", expiryClock, time.UTC, expiryEqual)
		}
	}
	env := jwoTestParse(t, `{"expiresAt":"2026-07-29T10:00:00.000999999Z","expires_at":"2026-07-29T05:00:00-05:00","payload":{"expiresAt":"2026-07-29T12:00:00+02:00","expires_at":"2026-07-29T10:00:00Z"}}`)
	checkCommandExpiry(t, env, "OPEN_FOR_DURATION", expiryClock, time.UTC, expiryEqual)
}

func TestSyncCommandExpiryPrecision(t *testing.T) {
	for _, tc := range []struct{ stamp, want string }{
		{"2026-07-29T09:59:59.999999999Z", `{"result":"EXPIRED","reason":"effect_expired","expiresAt":"2026-07-29T09:59:59.999Z","terminal":true}`},
		{"2026-07-29T10:00:00.000999999Z", expiryEqual},
		{"2026-07-29T10:00:00.001Z", `{"result":"EXPIRED","reason":"effect_expired","expiresAt":"2026-07-29T10:00:00.001Z","terminal":false}`},
	} {
		env := jsvalue.Obj(jsvalue.Property("expires_at", jsvalue.Str(tc.stamp)))
		checkCommandExpiry(t, env, "SET_STREGA_FLUSHING", "2026-07-29T10:00:00.000123456Z", time.UTC, tc.want)
	}
}

func TestSyncCommandExpiryZone(t *testing.T) {
	loc := time.FixedZone("fixture", 2*3600)
	env := jwoTestParse(t, `{"payload":{"expiresAt":"2026-07-29T12:00:00","expires_at":"2026-07-29T10:00:00Z"}}`)
	checkCommandExpiry(t, env, "VALVE_COMMAND", "2026-07-29T12:00:00", loc, expiryEqual)
	checkCommandExpiry(t, env, "VALVE_COMMAND", expiryClock, time.UTC, expiryInvalid)
}

func TestSyncCommandExpiryInvalid(t *testing.T) {
	for _, raw := range []string{
		`{"expiresAt":"not-an-instant"}`,
		`{"expiresAt":"2026-07-29T10:00:00Z","expires_at":"2026-07-29T10:00:01Z"}`,
		`{"payload":{"expires_at":"2026-07-29T10:00:00Z","expiresAt":"2026-07-29T10:00:00.001Z"}}`,
		`{"expiresAt":"2026-07-29T10:00:00Z","payload":{"expires_at":"bad"}}`,
		// Only text is an expiry: 2030 is no year.
		`{"payload":{"expires_at":2030}}`,
		`{"expiresAt":2030}`,
		`{"payload":{"expires_at":1900000000000}}`,
		`{"payload":{"expires_at":0}}`,
		`{"payload":{"expires_at":["2030-01-01T00:00:00Z"]}}`,
		// These convert to blank text, or not at all, and are not absent.
		`{"expiresAt":[]}`,
		`{"expiresAt":[null]}`,
		`{"expires_at":[" "]}`,
		`{"expiresAt":{"toString":0}}`,
		`{"expiresAt":"2030-01-01T00:00:00Z","payload":{"expires_at":[]}}`,
		`{"payload":{"expires_at":[null],"expiresAt":"2030-01-01T00:00:00Z"}}`,
		`{"payload":{"expires_at":"2030-01-01T00:00:00Z","expiresAt":{"toString":null}}}`,
		`{"payload":{"expires_at":2030,"expiresAt":"2030-01-01T00:00:00Z"}}`,
		`{"payload":{"expires_at":"2030-01-01T00:00:00Z","expiresAt":2030}}`,
		// These pass the year 9999 in UTC.
		`{"payload":{"expires_at":"9999-12-31T23:59:59-01:00"}}`,
		`{"expiresAt":"9999-12-31T23:59:59-01:00"}`,
		`{"payload":{"expires_at":"+010000-01-01T00:00:00Z"}}`,
		`{"payload":{"expires_at":"2026-07-29T10:00:00Z","expiresAt":"bad"}}`,
		`{"expiresAt":false}`,
	} {
		checkCommandExpiry(t, jwoTestParse(t, raw), "SET_STREGA_PARTIAL_OPENING", "bad clock", time.UTC, expiryInvalid)
	}
}

// The payload's expiry decides. The delivery's counts only without one and is
// never compared: the cloud writes the payload with nanoseconds, and its
// database rounds the delivery's to microseconds.
func TestSyncCommandExpiryPayloadDecides(t *testing.T) {
	expired := func(at string, terminal bool) string {
		return fmt.Sprintf(`{"result":"EXPIRED","reason":"effect_expired","expiresAt":%q,"terminal":%t}`, at, terminal)
	}
	for _, tc := range []struct{ raw, want string }{
		{`{"expiresAt":"2026-07-29T10:05:00.124Z","payload":{"expires_at":"2026-07-29T10:05:00.123999700Z"}}`, expired("2026-07-29T10:05:00.123Z", false)},
		{`{"expiresAt":"2026-07-29T10:00:00.001Z","payload":{"expires_at":"2026-07-29T10:00:00.000999700Z"}}`, expiryEqual},
		{`{"expiresAt":"2026-07-29T09:00:00Z","payload":{"expiresAt":"2026-07-29T10:00:01Z"}}`, expired("2026-07-29T10:00:01.000Z", false)},
		{`{"expiresAt":"2026-07-29T11:00:00Z","payload":{"expires_at":"2026-07-29T10:00:00Z"}}`, expiryEqual},
		{`{"expiresAt":"bad","expires_at":"2026-07-29T11:00:00Z","payload":{"expires_at":"2026-07-29T10:00:00Z"}}`, expiryEqual},
		{`{"expiresAt":"2026-07-29T10:00:00Z","payload":{"expires_at":null,"expiresAt":" "}}`, expiryEqual},
		{`{"payload":{"expires_at":"9999-12-31T23:59:59.999Z"}}`, expired("9999-12-31T23:59:59.999Z", false)},
	} {
		for kind := range map[string]bool{valveOpen: true, "VALVE_COMMAND": true, "SET_STREGA_TIMED_ACTION": true, "SET_STREGA_FLUSHING": true} {
			checkCommandExpiry(t, jwoTestParse(t, tc.raw), kind, expiryClock, time.UTC, tc.want)
		}
	}
}

// Java writes up to nine fraction digits. They are cut to milliseconds, never
// rounded up, by the fence and by the reader of stored instants alike.
func TestSyncCommandExpiryNanoseconds(t *testing.T) {
	for _, tc := range []struct{ stamp, want string }{
		{"2026-07-29T10:00:00.123999700Z", "2026-07-29T10:00:00.123Z"},
		{"2026-07-29T10:00:00.999999999Z", "2026-07-29T10:00:00.999Z"},
		{"2026-07-29T10:00:00.000000001Z", "2026-07-29T10:00:00.000Z"},
		{"2026-07-29T10:00:00.100000000Z", "2026-07-29T10:00:00.100Z"},
		{"2026-07-29T12:00:00.123999700+02:00", "2026-07-29T10:00:00.123Z"},
	} {
		v := jsvalue.Str(tc.stamp)
		at, ok := parseCommandExpiry(v)
		if effect := valveISO(valveEffectInstant(v)); !ok || valveISO(at) != tc.want || effect != tc.want {
			t.Fatal(tc.stamp, valveISO(at), ok, effect, "want", tc.want)
		}
	}
}

func TestSyncCommandExpiryClock(t *testing.T) {
	env := jwoTestParse(t, `{"expires_at":"2026-07-29T10:00:00Z"}`)
	got, err := valveCommandExpiry(env, "OPEN_FOR_DURATION", "not-a-clock")
	if err == nil || err.Error() != "invalid_runtime_clock" || got.Kind != jsvalue.Null {
		t.Fatal(got, err)
	}
}

const expiryPollItems = `[{"commandId":97,"commandType":"OPEN_FOR_DURATION","expiresAt":"2026-07-29T10:00:00Z","expires_at":"bad","leaseExpiresAt":"2025-01-01T00:00:00Z","payload":{"durationMinutes":1}},{"commandId":98,"commandType":"OPEN_FOR_DURATION","expiresAt":"bad","payload":{"durationMinutes":1,"expires_at":"2026-07-29T10:00:00Z"}}]`

func checkExpiryPoll(t *testing.T, h *cycleRig, items []jsvalue.Value) {
	t.Helper()
	if len(items) != 2 {
		t.Fatal(len(items))
	}
	before := jwrDB(t, h.b, "SELECT total_changes()")
	for i, item := range items {
		msg := guardDecision(t, item, true, jwrTestGateway, "pass")
		jwrWant(t, msg, "60", "payload", "duration_seconds")
		env := msg.Get("payload").Get(stationEnvelope)
		for _, key := range []string{"expiresAt", "expires_at", "leaseExpiresAt"} {
			jwrWant(t, env, "undefined", key)
		}
		want := "null"
		if i == 0 {
			jwrWant(t, msg, `"2025-01-01T00:00:00Z"`, "payload", "leaseExpiresAt")
		} else {
			jwrWant(t, env, `"2026-07-29T10:00:00Z"`, "payload", "expires_at")
			want = expiryEqual
		}
		checkCommandExpiry(t, env, env.Get("commandType").MustString(), expiryClock, time.UTC, want)
	}
	h.check("SELECT total_changes()", before)
	for _, table := range []string{"applied_commands", "command_ack_outbox"} {
		h.check("SELECT count(*) FROM "+table, "0")
	}
}

func TestSyncCommandExpiryPoll(t *testing.T) {
	h := refreshRig(t)
	checkExpiryPoll(t, h, h.poll(cycleAnswer(200, expiryPollItems)).normal)
}

func TestSyncCommandExpiryForce(t *testing.T) {
	h := newForceRig(t)
	h.runForce(h.admin, 200, func(r *http.Request) (*http.Response, error) {
		if r.Method == "GET" {
			return cycleReply(200, `{"commands":`+expiryPollItems+`}`), nil
		}
		return forceOK(r)
	})
	checkExpiryPoll(t, h.cycleRig, h.commands)
}
