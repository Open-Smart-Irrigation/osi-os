package main

import (
	"testing"
)

// DELETE /api/irrigation-zones/:id on the membership fixture
// (zone_membership_test.go): North (11) holds the valve, the probe and the
// station and has a viewer grant; South (12) has only a station link;
// Theirs (13) belongs to another account.

const zoneRemoved = `{"message":"Zone removed successfully","zone_uuid":"22222222-2222-4222-8222-222222222222","disabledSchedules":0,"clear_results":[]}`

func zoneDeleteExpect(t *testing.T, b *backend, id, token string, status int, reply string) string {
	t.Helper()
	w := membershipCall(b, "DELETE", "/api/irrigation-zones/"+id, token, "")
	membershipExpect(t, w, status, reply)
	return w.Body.String()
}

// zoneDeleteRows is what the tombstone writes for a zone, in one string.
func zoneDeleteRows(t *testing.T, b *backend, id string) string {
	t.Helper()
	var value storedValue
	err := b.db.QueryRow(`SELECT
		(SELECT (deleted_at IS NOT NULL)||':'||sync_version FROM irrigation_zones WHERE id=?1)||'|'||
		(SELECT COUNT(*) FROM devices WHERE irrigation_zone_id=?1)||'|'||
		(SELECT COUNT(*) FROM user_zone_assignments WHERE zone_uuid=(SELECT zone_uuid FROM irrigation_zones WHERE id=?1) AND deleted_at IS NULL)`, id).Scan(&value)
	if err != nil {
		t.Fatal(err)
	}
	return value.jsString()
}

func TestZoneDeleteLegacy(t *testing.T) {
	b := membershipBackend(t, "", membershipSWTPolicy, membershipSchedule, membershipOccurrence, membershipLinked)
	farmer := historySessionToken(t, 1, "farmer")
	before := membershipUnchanged(t, b)
	zoneDeleteExpect(t, b, "12", "", 401, "")
	zoneDeleteExpect(t, b, "abc", farmer, 400, `{"message":"Invalid zone ID"}`)
	zoneDeleteExpect(t, b, "13", farmer, 404, `{"message":"zone not found"}`)
	zoneDeleteExpect(t, b, "99", farmer, 404, `{"message":"zone not found"}`)
	if membershipUnchanged(t, b) != before {
		t.Fatal("a refused delete wrote")
	}

	zoneDeleteExpect(t, b, "12", farmer, 200, zoneRemoved)
	if got := zoneDeleteRows(t, b, "12"); got[:2] != "1:" {
		t.Fatalf("South = %s", got)
	}
	zoneDeleteExpect(t, b, "12", farmer, 404, `{"message":"zone not found"}`)

	// North carries a managed valve: its plan is retired, the clear is
	// prepared with no radio transport and the answer is 202.
	body := zoneDeleteExpect(t, b, "11", farmer, 202, "")
	jwrWant(t, jwoTestParse(t, body), `"11111111-1111-4111-8111-111111111111"`, "zone_uuid")
	jwrWant(t, jwoTestParse(t, body), `"Zone removed successfully"`, "message")
	clear := jwoTestParse(t, body).Get("clear_results")
	if len(clear.List) != 1 {
		t.Fatalf("clear_results %s", body)
	}
	jwrWant(t, clear.List[0], "true", "pending")
	jwrWant(t, clear.List[0], `"A840410000000001"`, "device_eui")
	jwrWant(t, clear.List[0], `"transport_unavailable"`, "reason")
	if got := zoneDeleteRows(t, b, "11"); got[:2] != "1:" || got[len(got)-4:] != "|0|0" {
		t.Fatalf("North = %s", got)
	}
	membershipRead(t, b, "SELECT (deleted_at IS NOT NULL)||':'||enabled FROM irrigation_policies", "1:0")
	membershipRead(t, b, "SELECT (deleted_at IS NOT NULL)||':'||enabled FROM valve_schedules", "1:0")
	membershipRead(t, b, "SELECT state||':'||decision_reason FROM irrigation_occurrences", "SKIPPED:zone_deleted")
	membershipRead(t, b, "SELECT COUNT(*) FROM sync_outbox WHERE op='ZONE_DELETED'", "2")
	if writerTail(&b.valves, membershipValve) != nil {
		t.Fatal("valve writer held after the answer")
	}
}

func TestZoneDeleteScoped(t *testing.T) {
	b := membershipBackend(t, "1", systemBoss)
	farmer := historySessionToken(t, 1, "farmer")
	before := membershipUnchanged(t, b)
	zoneDeleteExpect(t, b, "12", "", 401, `{"message":"Unauthorized"}`)
	zoneDeleteExpect(t, b, "11", historySessionToken(t, 3, "viewer"), 403, `{"message":"Forbidden"}`)
	zoneDeleteExpect(t, b, "abc", farmer, 400, `{"message":"Invalid zone ID"}`)
	zoneDeleteExpect(t, b, "13", farmer, 404, `{"message":"zone not found"}`)
	// North has the viewer's grant besides the farmer's ownership.
	zoneDeleteExpect(t, b, "11", farmer, 409, `{"message":"zone has other scope holders; admin required"}`)
	if membershipUnchanged(t, b) != before {
		t.Fatal("a refused delete wrote")
	}
	zoneDeleteExpect(t, b, "12", farmer, 200, zoneRemoved)
	// An admin may delete a zone others hold; no valve plan, so 200.
	zoneDeleteExpect(t, b, "11", historySessionToken(t, 5, "boss"), 200, "")
	if got := zoneDeleteRows(t, b, "11"); got[:2] != "1:" || got[len(got)-4:] != "|0|0" {
		t.Fatalf("North = %s", got)
	}
}
