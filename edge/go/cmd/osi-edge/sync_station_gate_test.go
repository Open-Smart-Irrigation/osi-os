package main

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"osi-edge/internal/jsvalue"
)

const stationEnvelope = "_pendingCommandEnvelope"

// A second query from inside the recorder requires both the statement gate
// and the single SQLite connection to have been released.
func (h *stationCmdRig) gate(cmd jsvalue.Value, station bool) jsvalue.Value {
	h.t.Helper()
	original := rainJSON(cmd)
	before := jwrDB(h.t, h.b, "SELECT total_changes()")
	calls := 0
	var got jsvalue.Value
	err := h.b.gateStationCommand(h.t.Context(), cmd, func(owner bool, item jsvalue.Value) {
		calls++
		if owner != station {
			h.t.Fatal("wrong owner", owner)
		}
		ctx, cancel := context.WithTimeout(h.t.Context(), time.Second)
		defer cancel()
		var changes string
		if err := h.b.db.QueryRowContext(ctx, "SELECT total_changes()").Scan(&changes); err != nil || changes != before {
			h.t.Fatal("gate held DB or wrote", changes, err)
		}
		got = item
	})
	if err != nil || calls != 1 || original != rainJSON(cmd) {
		h.t.Fatal("gate failed or changed input", err, calls)
	}
	h.check("SELECT total_changes()", before)
	return got
}

func TestSyncStationGateBypass(t *testing.T) {
	h := stationFixture(newStationUnclaim(t))
	h.b.historyExec(t, "CREATE TEMP VIEW devices AS SELECT 1 AS broken")
	for _, v := range []jsvalue.Value{
		jsvalue.Str("{"), jsvalue.Str("null"), jsvalue.Nil(),
		jwoTestParse(t, stationItem),
		jwoTestParse(t, `{"_pendingCommandEnvelope":{"commandType":"UPSERT_DEVICE_FLAGS","aggregateKey":"A840410000000003"}}`),
	} {
		if rainJSON(h.gate(v, false)) != rainJSON(v) {
			t.Fatal("changed passthrough")
		}
	}
}

func TestSyncStationGateLookup(t *testing.T) {
	h := stationFixture(newStationUnclaim(t, stationPair))
	cmd := flagsPoll(t, h.cycleRig, stationItem)
	h.b.historyExec(t, "CREATE TEMP VIEW devices AS SELECT 1 AS broken")
	before := jwrDB(t, h.b, "SELECT total_changes()")
	if err := h.b.gateStationCommand(t.Context(), cmd, func(bool, jsvalue.Value) { t.Fatal("output on failed lookup") }); err == nil {
		t.Fatal("missing lookup error")
	}
	h.check("SELECT total_changes()", before)
	h.check("SELECT count(*) FROM command_ack_outbox", "0")
	h.check("SELECT count(*) FROM applied_commands", "0")
}

func TestSyncStationGateIdentity(t *testing.T) {
	h := stationFixture(newStationUnclaim(t, stationPair))
	h.b.historyExec(t, "CREATE TEMP VIEW applied_commands AS SELECT 1 AS broken")
	for _, raw := range []string{stationItem, strings.Replace(stationItem, membershipStation, membershipFree, 1), strings.Replace(stationItem, `"deviceEui":"`+membershipStation, `"deviceEui":"`+membershipFree, 1), strings.ReplaceAll(stationItem, membershipStation, " a840410000000003 ")} {
		cmd := flagsPoll(t, h.cycleRig, raw)
		out := h.gate(cmd, true)
		jwrWant(t, out, `"0016C001F1000001"`, stationEnvelope, "leasedToGateway")
	}
	for _, key := range []string{membershipFree, "A840410000000099", "bad"} {
		out := h.gate(flagsPoll(t, h.cycleRig, strings.ReplaceAll(stationItem, membershipStation, key)), false)
		jwrWant(t, out, `"0016C001F1000001"`, stationEnvelope, "leasedToGateway")
	}
	cmd := flagsPoll(t, h.cycleRig, stationItem)
	h.b.historyExec(t, "UPDATE devices SET deleted_at='gone' WHERE name='Station'")
	h.gate(cmd, false)
	h.check(stationLinks, "1")
}

func TestSyncStationGateLease(t *testing.T) {
	h := stationFixture(newStationUnclaim(t, stationPair))
	for _, tc := range []struct{ replacement, want string }{
		{"", "null"}, {`"leasedToGateway":null,`, "null"}, {`"leasedToGateway":"0016C001F1000002",`, `"0016C001F1000002"`},
	} {
		raw := strings.Replace(stationItem, `"leasedToGateway":"0016C001F1000001",`, tc.replacement, 1)
		// A pre-existing nested lease cannot authorize an unleased poll item.
		cmd := h.leased(raw)
		out := h.gate(cmd, true)
		jwrWant(t, out, tc.want, stationEnvelope, "leasedToGateway")
		jwrWant(t, cmd, `"0016C001F1000001"`, stationEnvelope, "leasedToGateway")
		h.submit(out, "lease_gateway_unavailable_or_mismatch")
	}
	h.check(stationLinks, "1")
	h.check("SELECT count(*) FROM command_ack_outbox", "0")
	h.check("SELECT count(*) FROM applied_commands", "0")
}

func TestSyncStationGatePayload(t *testing.T) {
	h := stationFixture(newStationUnclaim(t, stationPair))
	raw := strings.Replace(stationItem, `"payload":{`, `"payload":{"leasedToGateway":"0016C001F1000002",`, 1)
	cmd := flagsPoll(t, h.cycleRig, raw)
	out := h.gate(cmd, true)
	jwrWant(t, out, `"0016C001F1000001"`, stationEnvelope, "leasedToGateway")
	jwrWant(t, out, `"0016C001F1000002"`, stationEnvelope, "payload", "leasedToGateway")
	ack := jwoTestParse(t, h.submit(out, ""))
	jwrWant(t, ack, `"malformed_command"`, "reasonCode")
	raw = strings.Replace(raw, `"leasedToGateway":"0016C001F1000001",`, "", 1)
	raw = strings.Replace(raw, "0016C001F1000002", jwrTestGateway, 1)
	out = h.gate(flagsPoll(t, h.cycleRig, raw), true)
	jwrWant(t, out, "null", stationEnvelope, "leasedToGateway")
	h.submit(out, "lease_gateway_unavailable_or_mismatch")
	h.check(stationLinks, "1")
}

func TestSyncStationGateString(t *testing.T) {
	h := stationFixture(newStationUnclaim(t))
	cmd := flagsPoll(t, h.cycleRig, stationItem)
	env := editCopy(cmd.Get(stationEnvelope))
	env.Set(jsvalue.Property("commandType", jsvalue.Str(" unclaim_device ")))
	cmd.Set(jsvalue.Property(stationEnvelope, env))
	wire := jsvalue.Str(rainJSON(cmd))
	if h.gate(wire, true).MustString() != wire.MustString() {
		t.Fatal("rewrote string")
	}
	jwrWant(t, h.gate(cmd, true), `"0016C001F1000001"`, stationEnvelope, "leasedToGateway")
}

func (h *stationCmdRig) throughGate(cmd jsvalue.Value) {
	h.t.Helper()
	h.submit(cmd, "lease_gateway_unavailable_or_mismatch")
	out := h.gate(cmd, true)
	if h.submit(out, "") != stationApplied {
		h.t.Fatal("first decision", h.bodies)
	}
	before := jwrDB(h.t, h.b, "SELECT total_changes()")
	if h.submit(h.gate(cmd, true), "") != stationApplied {
		h.t.Fatal("replay")
	}
	h.check("SELECT total_changes()", before)
	h.check("SELECT count(*) FROM applied_commands WHERE binding_hash='"+stationDigest+"'", "1")
	h.check("SELECT count(*) FROM command_ack_outbox", "1")
	h.check(stationLinks, "0")
}

func TestSyncStationGatePoll(t *testing.T) {
	h := stationFixture(stationPolicyRig(t))
	h.throughGate(flagsPoll(t, h.cycleRig, stationItem))
	if len(h.clears) != 1 {
		t.Fatal("clear count", len(h.clears))
	}
}

func TestSyncStationGateForce(t *testing.T) {
	f := newForceRig(t)
	f.runForce(f.admin, 200, func(r *http.Request) (*http.Response, error) {
		if r.Method == "GET" {
			return cycleReply(200, `{"commands":[`+stationItem+`]}`), nil
		}
		return forceOK(r)
	})
	if len(f.commands) != 1 {
		t.Fatal("force poll")
	}
	h := stationFixture(newStationUnclaim(t, stationPair))
	h.throughGate(f.commands[0])
}

func TestSyncStationGateDisagreement(t *testing.T) {
	h := stationFixture(newStationUnclaim(t, stationPair))
	raw := strings.Replace(stationItem, membershipStation, membershipFree, 1)
	out := h.gate(flagsPoll(t, h.cycleRig, raw), true)
	ack := jwoTestParse(t, h.submit(out, ""))
	jwrWant(t, ack, `"REJECTED_PERMANENT"`, "result")
	jwrWant(t, ack, `"malformed_command"`, "reasonCode")
	h.check(stationLinks, "1")
}

func TestSyncStationGateDrift(t *testing.T) {
	h := stationFixture(newStationUnclaim(t, stationPair))
	cmd := flagsPoll(t, h.cycleRig, stationItem)
	calls := 0
	err := h.b.gateStationCommand(t.Context(), cmd, func(owner bool, item jsvalue.Value) {
		if !owner {
			t.Fatal("ordinary fallback")
		}
		calls++
		h.b.historyExec(t, "UPDATE devices SET type_id='KIWI_SENSOR' WHERE name='Station'")
		h.submit(item, "unidentifiable_device")
	})
	if err != nil || calls != 1 {
		t.Fatal(err, calls)
	}
	h.check("SELECT count(*) FROM applied_commands", "0")
	h.check("SELECT count(*) FROM command_ack_outbox", "0")
}

func TestSyncStationGateConflict(t *testing.T) {
	h := stationFixture(newStationUnclaim(t, stationPair))
	h.throughGate(flagsPoll(t, h.cycleRig, stationItem))
	raw := strings.Replace(stationItem, "11111111-", "22222222-", 1)
	cmd := flagsPoll(t, h.cycleRig, raw)
	before := jwrDB(t, h.b, "SELECT total_changes()")
	h.submit(h.gate(cmd, true), "command_id_binding_conflict")
	h.check("SELECT total_changes()", before)
	h.check("SELECT result_detail FROM applied_commands", stationApplied)
}
