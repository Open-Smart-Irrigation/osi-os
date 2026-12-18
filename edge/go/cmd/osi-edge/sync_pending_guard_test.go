package main

import (
	"fmt"
	"net/http"
	"sort"
	"strings"
	"testing"
	"time"

	"osi-edge/internal/jsvalue"
)

func guardDecision(t *testing.T, item jsvalue.Value, loaded bool, gateway, want string) jsvalue.Value {
	t.Helper()
	before := rainJSON(item)
	var out jsvalue.Value
	var path string
	calls := 0
	record := func(which string) func(jsvalue.Value) {
		return func(v jsvalue.Value) { calls++; path = which; out = v }
	}
	g := pendingGuard{loaded: loaded, gateway: gateway, now: func() time.Time { return time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC) }, pass: record("pass"), refuse: record("refuse")}
	if err := g.admit(item); err != nil {
		t.Fatal(err)
	}
	if path != want || calls > 1 || rainJSON(item) != before {
		t.Fatalf("path %q want %q calls %d for %s: %s", path, want, calls, before, rainJSON(out))
	}
	if path == "pass" {
		if jwrJSON(t, out, "payload", stationEnvelope) != jwrJSON(t, item, stationEnvelope) {
			t.Fatal("changed envelope")
		}
		if out.Get("payload").Get("_commandTypeRecognized").Kind != jsvalue.Undefined {
			t.Fatal("recognition leaked into payload")
		}
	}
	if path == "refuse" {
		jwrWant(t, out, `"REJECTED_PERMANENT"`, "payload", "result")
		jwrWant(t, out, "1", "qos")
	}
	return out
}

func guardItem(t *testing.T, raw, want string) jsvalue.Value {
	t.Helper()
	path := "pass"
	if want != "" {
		path = "refuse"
	}
	out := guardDecision(t, jwoTestParse(t, raw), true, jwrTestGateway, path)
	if want != "" {
		jwrWant(t, out, fmt.Sprintf("%q", want), "payload", "reason")
	} else {
		jwrWant(t, out, "true", "_commandTypeRecognized")
	}
	return out.Get("payload")
}

func TestSyncPendingGuardRegistry(t *testing.T) {
	// SHA-256 of sorted "name=requires_duration\n" rows independently read
	// from cmd-type-registry and reject-indefinite-open at 86d3e16c.
	for _, tc := range []struct {
		loaded bool
		count  int
		digest string
	}{
		{true, 62, "4648de5cdeece292f6ce52dcb2e9c6c7967e9f7bd557befd4636140cd7e276f5"},
		{false, 59, "610ad278057eae70e9bad2467cd47fbe50024ef7a62b14ea139b47d106769cf4"},
	} {
		var rows []string
		g := pendingGuard{loaded: tc.loaded}
		for key := range pendingRequiresDuration {
			if duration, ok := g.entry(key); ok {
				rows = append(rows, fmt.Sprintf("%s=%t\n", key, duration))
			}
		}
		sort.Strings(rows)
		if len(rows) != tc.count || historyDigest(strings.Join(rows, "")) != tc.digest {
			t.Fatal(tc.loaded, len(rows))
		}
	}
}

func TestSyncPendingGuardFallback(t *testing.T) {
	for _, kind := range []string{"UPSERT_DEVICE_INSTALLATION_LOCATION", "UPSERT_DEVICE_RADIO_CONFIGURATION", "UPSERT_JOURNAL_ENTRY_BATCH", "UNCLAIM_DEVICE", "UNKNOWN"} {
		v := jwoTestParse(t, fmt.Sprintf(`{"commandType":%q,"commandId":96}`, kind))
		if kind == "UNKNOWN" {
			out := guardDecision(t, v, true, "", "refuse")
			jwrWant(t, out, `"unknown_command_type"`, "payload", "reason")
		} else {
			jwrWant(t, guardDecision(t, v, true, "", "pass"), "true", "_commandTypeRecognized")
		}
		switch kind {
		case "UNCLAIM_DEVICE":
			jwrWant(t, guardDecision(t, v, false, "", "pass"), "true", "_commandTypeRecognized")
		case "UPSERT_JOURNAL_ENTRY_BATCH":
			if guardDecision(t, v, false, "", "pass").Get("_commandTypeRecognized").Kind != jsvalue.Undefined {
				t.Fatal("unexpected recognition")
			}
		default:
			guardDecision(t, v, false, "", "")
		}
	}
	for _, loaded := range []bool{false, true} {
		for _, kind := range []string{"JOURNAL", "journal_future", "new_journal", "new_journal_change"} {
			out := guardDecision(t, jsvalue.Obj(jsvalue.Property("commandType", jsvalue.Str(kind))), loaded, "", "pass")
			if out.Get("_commandTypeRecognized").Kind != jsvalue.Undefined {
				t.Fatal(kind)
			}
		}
	}
	guardItem(t, `{"commandId":1,"commandType":"JOURNALIST"}`, "unknown_command_type")
}

func TestSyncPendingGuardAliases(t *testing.T) {
	for _, raw := range []string{
		`{"command_type":" \u00a0close ","commandType":"OPEN","action":"other"}`,
		`{"command_type":false,"commandType":" close ","action":"OPEN"}`,
		`{"action":"Close"}`,
	} {
		jwrWant(t, guardItem(t, raw, ""), `"CLOSE"`, "command_type")
	}
	for _, loaded := range []bool{false, true} {
		out := guardDecision(t, jwoTestParse(t, `{"command_type":" open ","commandId":2,"duration_seconds":60}`), loaded, "", "refuse")
		jwrWant(t, out, `"indefinite_open_not_allowed"`, "payload", "reason")
	}
}

func TestSyncPendingGuardRefusal(t *testing.T) {
	v := jwoTestParse(t, `{"commandId":96,"command_id":"007","eventUuid":"evt","aggregateType":"DEVICE","aggregateKey":"key","appliedSyncVersion":0,"effectKey":"outer","effect_key":"inner","device_eui":" a840410000000001 ","deviceEui":"ignored","commandType":" open "}`)
	out := guardDecision(t, v, true, " 0016c001f1000001 ", "refuse")
	jwrWant(t, out, `{"topic":"devices/0016C001F1000001/command_ack","payload":{"commandId":"007","eventUuid":"evt","aggregateType":"DEVICE","aggregateKey":"key","appliedSyncVersion":0,"commandType":"OPEN","effectKey":"outer","deviceEui":"A840410000000001","result":"REJECTED_PERMANENT","reason":"indefinite_open_not_allowed","timestamp":"2026-01-02T12:00:00.000Z"},"qos":1}`)
	out = guardDecision(t, jwoTestParse(t, `{"command_id":null,"commandId":0,"devEui":" x ","effect_key":"e"}`), true, "", "refuse")
	jwrWant(t, out, `"devices/UNKNOWN/command_ack"`, "topic")
	jwrWant(t, out, `{"commandId":0,"eventUuid":null,"aggregateType":null,"aggregateKey":null,"appliedSyncVersion":null,"commandType":null,"effectKey":"e","deviceEui":"X","result":"REJECTED_PERMANENT","reason":"unknown_command_type","timestamp":"2026-01-02T12:00:00.000Z"}`, "payload")
	for _, raw := range []string{`{"commandType":"OPEN"}`, `{"commandType":"OPEN","commandId":null}`, `{"commandType":"OPEN","command_id":"","commandId":96}`, `{"commandType":"UNKNOWN","commandId":""}`} {
		guardDecision(t, jwoTestParse(t, raw), true, "", "")
	}
}

func TestSyncPendingGuardActions(t *testing.T) {
	for _, fields := range []string{
		`"commandType":"VALVE_COMMAND","action":"OPEN"`,
		`"commandType":"VALVE_COMMAND","valveAction":"OPEN_FOR_DURATION"`,
		`"commandType":"SET_STREGA_TIMED_ACTION","action":"close","valveAction":"OPEN"`,
		`"commandType":"SET_STREGA_TIMED_ACTION"`,
	} {
		guardItem(t, `{"commandId":2,`+fields+`}`, "valve_action_not_allowed")
	}
	for _, fields := range []string{
		`"commandType":"VALVE_COMMAND","action":" open_for_duration "`,
		`"commandType":"SET_STREGA_TIMED_ACTION","valveAction":" open "`,
	} {
		guardItem(t, `{"commandId":2,"duration_seconds":1,`+fields+`}`, "")
	}
}

func TestSyncPendingGuardSeconds(t *testing.T) {
	for _, tc := range []struct{ fields, want string }{
		{`"duration_seconds":"3","durationMinutes":8`, "3"},
		{`"duration_seconds":0,"durationMinutes":"1.5","duration_minutes":2`, "90"},
		{`"durationMinutes":"bad","duration_minutes":2`, "120"},
		{`"duration_minutes":0.25`, "15"},
		{`"duration_seconds":true`, "1"},
	} {
		v := guardItem(t, `{"commandType":"OPEN_FOR_DURATION","commandId":3,`+tc.fields+`}`, "")
		jwrWant(t, v, tc.want, "duration_seconds")
	}
	for _, fields := range []string{`"duration_seconds":null`, `"duration_seconds":"Infinity"`, `"duration_seconds":"0","durationMinutes":1`, `"durationMinutes":-1,"duration_minutes":1`, `"amount":2,"unit":"MINUTES"`} {
		guardItem(t, `{"commandType":"OPEN_FOR_DURATION","commandId":3,`+fields+`}`, "missing_or_invalid_duration")
	}
}

const guardTimed = `{"commandType":"SET_STREGA_TIMED_ACTION","commandId":4,"action":"OPEN",`

func TestSyncPendingGuardAmount(t *testing.T) {
	for _, tc := range []struct{ fields, want string }{
		{`"amount":1,"unit":" seconds "`, "1"},
		{`"amount":"255","unit":"MINUTES"`, "15300"},
		{`"amount":4,"unit":"hours"`, "14400"},
		{`"duration_seconds":"bad","amount":2,"unit":"SECONDS"`, "2"},
		{`"duration_seconds":3,"amount":4,"unit":"HOURS"`, "3"},
	} {
		jwrWant(t, guardItem(t, guardTimed+tc.fields+"}", ""), tc.want, "duration_seconds")
	}
	for _, fields := range []string{`"unit":"SECONDS","amount":0`, `"unit":"MINUTES","amount":256`, `"unit":"HOURS","amount":1.5`, `"unit":"DAYS","amount":2`, `"duration_seconds":-1,"amount":1,"unit":"SECONDS"`} {
		guardItem(t, guardTimed+fields+"}", "missing_or_invalid_duration")
	}
	guardItem(t, guardTimed+`"amount":5,"unit":"HOURS"}`, "duration_out_of_range")
}

func TestSyncPendingGuardLimit(t *testing.T) {
	for _, prefix := range []string{guardTimed, `{"commandType":"VALVE_COMMAND","action":"OPEN_FOR_DURATION","commandId":4,`} {
		guardItem(t, prefix+`"duration_seconds":15300}`, "")
		guardItem(t, prefix+`"duration_seconds":15300.01}`, "duration_out_of_range")
	}
	// Classification only. No downstream authorization or actuator exists here.
	for _, kind := range []string{"OPEN_FOR_DURATION", "UC512_OPEN_FOR_DURATION"} {
		prefix := fmt.Sprintf(`{"commandId":4,"commandType":%q`, kind)
		guardItem(t, prefix+"}", "missing_or_invalid_duration")
		guardItem(t, prefix+`,"duration_seconds":15301}`, "")
	}
}

func TestSyncPendingGuardPoll(t *testing.T) {
	h := stationFixture(newStationUnclaim(t, stationPair))
	cmd := flagsPoll(t, h.cycleRig, stationItem)
	before := jwrDB(t, h.b, "SELECT total_changes()")
	msg := guardDecision(t, cmd, true, jwrTestGateway, "pass")
	jwrWant(t, msg, "true", "_commandTypeRecognized")
	jwrWant(t, msg, "undefined", "payload", stationEnvelope, "leasedToGateway")
	h.check("SELECT total_changes()", before)
	h.throughGate(msg.Get("payload"))
}

func TestSyncPendingGuardForce(t *testing.T) {
	f := newForceRig(t)
	f.runForce(f.admin, 200, func(r *http.Request) (*http.Response, error) {
		if r.Method == "GET" {
			return cycleReply(200, `{"commands":[`+stationItem+`]}`), nil
		}
		return forceOK(r)
	})
	if len(f.commands) != 1 {
		t.Fatal("force recording")
	}
	before := jwrDB(t, f.b, "SELECT total_changes()")
	msg := guardDecision(t, f.commands[0], false, jwrTestGateway, "pass")
	jwrWant(t, msg, "true", "_commandTypeRecognized")
	f.check("SELECT total_changes()", before)
	h := stationFixture(newStationUnclaim(t, stationPair))
	h.throughGate(msg.Get("payload"))
}

func TestSyncPendingGuardQueue(t *testing.T) {
	h := refreshRig(t)
	cmd := flagsPoll(t, h, `{"commandId":96,"commandType":"VALVE_COMMAND","payload":{"action":"OPEN_FOR_DURATION","deviceEui":"a840410000000001"}}`)
	before := jwrDB(t, h.b, "SELECT total_changes()")
	ack := guardDecision(t, cmd, true, jwrTestGateway, "refuse").Get("payload")
	jwrWant(t, ack, `"missing_or_invalid_duration"`, "reason")
	h.check("SELECT total_changes()", before)
	var records []string
	a := ackQueueAdapter{now: h.commandClock, record: func(body string) { records = append(records, body) }}
	if err := h.b.queueRecordedAck(t.Context(), ack, a); err != nil {
		t.Fatal(err)
	}
	if len(records) != 1 || jwrDB(t, h.b, queuePending, "96") != records[0] {
		t.Fatal("pending rejection")
	}
	h.check("SELECT result_detail FROM applied_commands WHERE command_id='96' AND result='REJECTED_PERMANENT' AND device_eui='A840410000000001'", records[0])
	got := jwoTestParse(t, records[0])
	jwrWant(t, got, `"NACKED"`, "status")
	jwrWant(t, got, `"missing_or_invalid_duration"`, "reason")
	h.check("SELECT count(*) FROM sync_inbox", "0")
}

func TestSyncPendingGuardIsolation(t *testing.T) {
	h := refreshRig(t)
	raw := `{"commandId":96,"commandType":"open_for_duration","payload":{"commandType":"bad","durationMinutes":2,"duration_seconds":0}}`
	cmd := flagsPoll(t, h, raw)
	out := guardDecision(t, cmd, true, jwrTestGateway, "pass")
	jwrWant(t, out, "120", "payload", "duration_seconds")
	jwrWant(t, out, "0", "payload", stationEnvelope, "payload", "duration_seconds")
	jwrWant(t, out, `"bad"`, "payload", stationEnvelope, "payload", "commandType")
	jwrWant(t, cmd, "0", "duration_seconds")
	for _, table := range []string{"applied_commands", "command_ack_outbox", "sync_inbox"} {
		h.check("SELECT count(*) FROM "+table, "0")
	}
}

func TestSyncPendingGuardInvalid(t *testing.T) {
	record := func(jsvalue.Value) { t.Fatal("unexpected output") }
	g := pendingGuard{loaded: true, pass: record, refuse: record, now: func() time.Time { return time.Time{} }}
	for _, raw := range []string{`null`, `[]`, `{"commandType":"OPEN_FOR_DURATION","duration_seconds":{"toString":null}}`} {
		if err := g.admit(jwoTestParse(t, raw)); err == nil {
			t.Fatal(raw)
		}
	}
	g.pass = nil
	if err := g.admit(jsvalue.Obj()); err == nil {
		t.Fatal("missing recorder")
	}
}
