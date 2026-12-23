package main

import (
	"fmt"
	"strconv"
	"testing"

	"osi-edge/internal/jsvalue"
)

// DELETE /api/devices/:deveui on the membership fixture (zone_membership_test.go):
// synthetic devices only, no ChirpStack client. As 0.9's local route, which
// passes push.lazyTransport (routes.js:370), the cleanup runs on the lazy
// radio, whose ensure() answers false (#877): the clear attempts nothing and
// stays pending (clear_send_pending: transport_unavailable);
// valve_6b_lazy_transport_test.go pins it.

const deviceDeleteHistory = `INSERT INTO device_data(deveui,recorded_at,swt_1) VALUES
	('A840410000000004','2026-01-01T00:00:00.000Z',12),('A840410000000001','2026-01-01T00:00:00.000Z',NULL)`

const deviceRemoved = `{"outcome":"not_applicable","reason":"not_a_valve","attempted":false,"device_eui":"%s","schedules_cleared":null,"clearing_downlinks_sent":0,"in_flight_cancel":null,"in_flight_cancel_error":null,"whole_queue_flushed":null,"may_still_hold_plan":false,"plan_clear_confirmed":false,"final":true}`

func deviceDeleteCall(t *testing.T, b *backend, eui, token string, status int) jsvalue.Value {
	t.Helper()
	w := membershipCall(b, "DELETE", "/api/devices/"+eui, token, "")
	if w.Code != status {
		t.Fatalf("DELETE %s = %d %s, want %d", eui, w.Code, w.Body.String(), status)
	}
	value, err := jsvalue.Parse(w.Body.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	return value
}

func TestDeviceDeleteLegacyUnclaim(t *testing.T) {
	b := membershipBackend(t, "", deviceDeleteHistory, membershipLinked)
	farmer := historySessionToken(t, 1, "farmer")
	got := deviceDeleteCall(t, b, "a840410000000004", farmer, 200)
	jwrWant(t, got, `{"message":"Device removed successfully","device_eui":"A840410000000004","gateway_device_eui":"0016C001F1000001","valve_cleanup":`+
		fmt.Sprintf(deviceRemoved, "A840410000000004")+`,"clear_results":[]}`)
	// Unclaim, not deletion: the row stays without owner or zone, and its
	// history stays with it.
	membershipRead(t, b, "SELECT COALESCE(user_id,'-')||':'||COALESCE(irrigation_zone_id,'-')||':'||(deleted_at IS NULL) FROM devices WHERE deveui='A840410000000004'", "-:-:1")
	membershipRead(t, b, "SELECT COUNT(*) FROM device_data WHERE deveui='A840410000000004'", "1")
	membershipRead(t, b, "SELECT COUNT(*) FROM sync_outbox WHERE op='DEVICE_UNCLAIMED' AND aggregate_key='A840410000000004'", "1")
	before := membershipUnchanged(t, b)
	for _, eui := range []string{"A840410000000004", "A840410000000005", "A8404100000000FF"} {
		jwrWant(t, deviceDeleteCall(t, b, eui, farmer, 404), `{"message":"Device not found or access denied","reason":"device_not_found"}`)
	}
	if membershipUnchanged(t, b) != before {
		t.Fatal("a refused delete wrote")
	}
	membershipExpect(t, membershipCall(b, "DELETE", "/api/devices/A840410000000002", "", ""), 401, "")
	if membershipUnchanged(t, b) != before {
		t.Fatal("an unauthenticated delete wrote")
	}
}

// A local weather station unclaim is a plain unclaim: its zone links stay
// (deviceUnclaim passes no cloud S2120 flag).
func TestDeviceDeleteLegacyStation(t *testing.T) {
	b := membershipBackend(t, "")
	got := deviceDeleteCall(t, b, membershipStation, historySessionToken(t, 1, "farmer"), 200)
	jwrWant(t, got, `"Device removed successfully"`, "message")
	membershipRead(t, b, "SELECT group_concat(zone_id) FROM weather_station_zones WHERE deveui='A840410000000003'", "11,12")
	membershipRead(t, b, "SELECT COALESCE(user_id,'-')||':'||COALESCE(irrigation_zone_id,'-') FROM devices WHERE deveui='A840410000000003'", "-:-")
}

// A managed valve: the plan is retired in the unclaim, the in-flight
// cancel and the clear find no transport, and the answer is still 200 with
// the cleanup outcome in valve_cleanup.
func TestDeviceDeleteLegacyValve(t *testing.T) {
	b := membershipBackend(t, "", deviceDeleteHistory, membershipSWTPolicy, membershipSchedule, membershipOccurrence)
	got := deviceDeleteCall(t, b, membershipValve, historySessionToken(t, 1, "farmer"), 200)
	jwrWant(t, got, `"A840410000000001"`, "device_eui")
	outcome := got.Get("valve_cleanup").Get("outcome").MustString()
	want := map[string]string{
		"failed":             "Device removed, but clearing the valve plan failed; the valve may keep its program.",
		"clearing_scheduled": "Device removed. Clearing the valve plan is scheduled; the valve may keep its program until it confirms the clear.",
	}[outcome]
	if want == "" {
		t.Fatalf("valve cleanup %s", jwrJSON(t, got, "valve_cleanup"))
	}
	jwrWant(t, got, strconv.Quote(want), "message")
	t.Logf("valve_cleanup %s", jwrJSON(t, got, "valve_cleanup"))
	jwrWant(t, got, "true", "valve_cleanup", "attempted")
	jwrWant(t, got, "true", "valve_cleanup", "final")
	membershipRead(t, b, "SELECT decision_reason FROM irrigation_occurrences", "device_unclaimed")
	membershipRead(t, b, "SELECT COUNT(*) FROM device_data WHERE deveui='A840410000000001'", "1")
	membershipRead(t, b, "SELECT COALESCE(user_id,'-') FROM devices WHERE deveui='A840410000000001'", "-")
	if writerTail(&b.valves, membershipValve) != nil {
		t.Fatal("valve writer held after the answer")
	}
}

func TestDeviceDeleteScoped(t *testing.T) {
	b := membershipBackend(t, "1", deviceDeleteHistory)
	farmer := historySessionToken(t, 1, "farmer")
	viewer := historySessionToken(t, 3, "viewer")
	before := membershipUnchanged(t, b)
	for _, c := range []struct {
		eui, token string
		status     int
		reply      string
	}{
		{membershipFree, "", 401, `{"message":"Unauthorized"}`},
		{membershipFree, viewer, 403, `{"message":"Forbidden"}`},
		{"A840410000000005", farmer, 404, `{"message":"Device not found"}`},
		{"A8404100000000FF", farmer, 404, `{"message":"Device not found"}`},
	} {
		membershipExpect(t, membershipCall(b, "DELETE", "/api/devices/"+c.eui, c.token, ""), c.status, c.reply)
	}
	if membershipUnchanged(t, b) != before {
		t.Fatal("a refused delete wrote")
	}
	// W10: a device in no zone is deletable by any writing role.
	jwrWant(t, deviceDeleteCall(t, b, membershipFree, farmer, 200), `{"message":"Device removed successfully","device_eui":"A840410000000004","gateway_device_eui":"0016C001F1000001","valve_cleanup":`+
		fmt.Sprintf(deviceRemoved, "A840410000000004")+`,"clear_results":[]}`)
	jwrWant(t, deviceDeleteCall(t, b, membershipSensor, farmer, 200), `"Device removed successfully"`, "message")
	membershipRead(t, b, "SELECT COUNT(*) FROM device_data", "2")
	// Without the owner check a second delete unclaims again, as
	// scopedDeviceDelete does.
	jwrWant(t, deviceDeleteCall(t, b, membershipFree, farmer, 200), `"Device removed successfully"`, "message")
}

// The route's valve cleanup on the synthetic ChirpStack device service on
// loopback (startStockRadio), as TestSyncPendingStockUnclaimTransport runs
// the cloud UNCLAIM_DEVICE: the in-flight cancel first (with an accepted
// open it flushes the queue and hands off), then the lifecycle clear.
func TestDeviceDeleteStockTransport(t *testing.T) {
	for _, tc := range []struct {
		open      bool
		calls     []string
		flushed   string
		reconcile string
	}{
		{false, stockRemovalList(true), "true", "none"},
		{true, append([]string{"get " + membershipValve, "flush " + membershipValve}, stockRemovalList(false)...), "true", "PENDING_OBSERVATION"},
	} {
		fixtures := []string{membershipSWTPolicy, membershipSchedule, membershipOccurrence}
		if tc.open {
			fixtures = append(fixtures, editPending, stockOpenAccepted)
		}
		b := membershipBackend(t, "", fixtures...)
		radio := startStockRadio(t)
		got := deviceDeleteCall(t, b, membershipValve, historySessionToken(t, 1, "farmer"), 200)
		stockCalls(t, radio, tc.calls)
		jwrWant(t, got, `"Device removed. Clearing the valve plan is scheduled; the valve may keep its program until it confirms the clear."`, "message")
		jwrWant(t, got, `"clearing_scheduled"`, "valve_cleanup", "outcome")
		jwrWant(t, got, "8", "valve_cleanup", "clearing_downlinks_sent")
		jwrWant(t, got, tc.flushed, "valve_cleanup", "whole_queue_flushed")
		jwrWant(t, got, "true", "valve_cleanup", "final")
		// push.js answers the clear with its required rows as read
		// before sending, still QUEUED: the scheduler deactivate (#877),
		// then all seven weekday clears.
		clears := got.Get("clear_results").List
		if len(clears) != 1 {
			t.Fatalf("clear_results = %s, want one clear", jwrJSON(t, got, "clear_results"))
		}
		jwrWant(t, clears[0], "8", "sent")
		jwrWant(t, clears[0], "8", "attempted")
		rows := clears[0].Get("rows").List
		if len(rows) != 8 {
			t.Fatalf("clear rows = %s, want 8", jwrJSON(t, clears[0], "rows"))
		}
		jwrWant(t, rows[0], "null", "weekday")
		jwrWant(t, rows[0], `"QUEUED"`, "state")
		jwrWant(t, rows[0], `"SCHEDULER_STATUS"`, "purpose")
		jwrWant(t, rows[0], `"32"`, "payload_hex")
		for day, row := range rows[1:] {
			jwrWant(t, row, strconv.Itoa(day), "weekday")
			jwrWant(t, row, `"QUEUED"`, "state")
			jwrWant(t, row, `"WEEKDAY_PLAN"`, "purpose")
		}
		membershipRead(t, b, "SELECT IFNULL(group_concat(reconciliation_state),'none') FROM valve_actuation_expectations", tc.reconcile)
		membershipRead(t, b, stockReadiness, "LIFECYCLE_CLEAR PENDING awaiting_clear_ack")
	}
}
