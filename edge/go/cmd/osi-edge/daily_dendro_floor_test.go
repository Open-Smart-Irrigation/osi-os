package main

import (
	"os"
	"strings"
	"testing"
	"time"

	"osi-edge/internal/jstimezone"
)

// Proof tests for the CTO Option 1 /etc/osi-clock-floor checkpoint against the
// unchanged Go DENDRO daily scheduler (e5cd5208b). No production code changed.
//
// Set OSI_DENDRO_FLOOR_UTC=2026-12-25T05:20:00Z to reproduce the failing
// baseline without a checkpoint (old /etc floor on an earlier UTC date).
// Default (or OSI_DENDRO_FLOOR_UTC=2026-12-26T05:20:00Z) exercises the
// hourly checkpoint floor.

func dendroZoneSetup(t *testing.T, recDate, recComputedAt string) *backend {
	t.Helper()
	t.Setenv("CHIRPSTACK_APP_ACTUATORS", "")
	b := newHistoryWorkspacesBackend(t, "0", respawnZone, respawnPair, respawnDaily,
		`INSERT OR REPLACE INTO sync_link_state(peer_node,linked,gateway_device_eui,updated_at) VALUES('cloud',1,'`+jwrTestGateway+`','2026-01-01T00:00:00.000Z')`)
	dailyExec(t, b, "UPDATE irrigation_schedules SET trigger_metric='DENDRO', last_triggered_at=NULL")
	dailyExec(t, b, `INSERT INTO zone_daily_recommendations(zone_id,date,irrigation_action,action_reasoning,computed_at)
		VALUES(1,?,'maintain','Steady growth',?)`, recDate, recComputedAt)
	return b
}

func runDendroCheckAt(t *testing.T, b *backend, at time.Time) (action, reason, lastTriggered string) {
	t.Helper()
	zones, err := queryZones(t.Context(), b.db, dailyZonesQuery)
	if err != nil || len(zones) != 1 {
		t.Fatalf("zones: %d %v", len(zones), err)
	}
	b.calendarClock = &soilTestClock{wall: at, up: 10 * time.Minute}
	err = b.evaluateDailyZone(t.Context(), zones[0])
	if scanErr := b.db.QueryRowContext(t.Context(), `SELECT action, reason FROM irrigation_events ORDER BY id DESC LIMIT 1`).Scan(&action, &reason); scanErr != nil {
		t.Fatalf("read latest event: %v", scanErr)
	}
	lastTriggered = jwrDB(t, b, "SELECT COALESCE(last_triggered_at,'none') FROM irrigation_schedules")
	if action == "IRRIGATE" != (err != nil && strings.Contains(err.Error(), "CHIRPSTACK_APP_ACTUATORS")) {
		t.Fatalf("unexpected dispatch result for %s/%s: %v", action, reason, err)
	}
	return action, reason, lastTriggered
}

// TestDendroRollbackAfterAbruptCutDoesNotDoubleIrrigate proves:
//   - Failing baseline (OSI_DENDRO_FLOOR_UTC=2026-12-25T05:20:00Z): without a
//     checkpoint, an abrupt cut at 06:02Z restores Dec 25 05:20Z, crosses
//     Dec 25 06:00Z, and issues a SECOND IRRIGATE on the same real day (FAIL).
//   - With checkpoint (default 2026-12-26T05:20:00Z): restores Dec 26 05:20Z,
//     crosses Dec 26 06:00Z, and suppresses the repeat on equal UTC date (PASS).
func TestDendroRollbackAfterAbruptCutDoesNotDoubleIrrigate(t *testing.T) {
	floorText := os.Getenv("OSI_DENDRO_FLOOR_UTC")
	if floorText == "" {
		floorText = "2026-12-26T05:20:00Z"
	}
	floor, err := time.Parse(time.RFC3339, floorText)
	if err != nil {
		t.Fatalf("bad OSI_DENDRO_FLOOR_UTC %q: %v", floorText, err)
	}

	b := dendroZoneSetup(t, "2026-12-26", "2026-12-26T05:00:00.000Z")

	// Boot 1: 06:00Z check fires normally and stores last_triggered_at.
	firstAt := nextDailyScheduleIn(dailyInstant("2026-12-26T05:20:00.000Z"), time.UTC)
	if !firstAt.Equal(dailyInstant("2026-12-26T06:00:00.000Z")) {
		t.Fatalf("first check = %s, want 2026-12-26T06:00:00Z", firstAt.Format(time.RFC3339))
	}
	act1, reason1, trig1 := runDendroCheckAt(t, b, firstAt)
	if act1 != "IRRIGATE" || reason1 != "scheduler_dendro" || trig1 != "2026-12-26T06:00:00.000Z" {
		t.Fatalf("boot 1: %s/%s trig=%s", act1, reason1, trig1)
	}

	// Abrupt power cut at 06:02Z; boot 2 starts at the restored floor.
	secondAt := nextDailyScheduleIn(floor, time.UTC)
	act2, reason2, trig2 := runDendroCheckAt(t, b, secondAt)
	irrigateCount := jwrDB(t, b, "SELECT count(*) FROM irrigation_events WHERE action='IRRIGATE'")
	t.Logf("floor=%s -> boot2 check=%s -> %s/%s (last_triggered_at=%s, total IRRIGATE=%s)",
		floor.Format(time.RFC3339), secondAt.Format(time.RFC3339), act2, reason2, trig2, irrigateCount)

	if act2 != "SKIP" || reason2 != "clock_jump_backward_suppressed" || irrigateCount != "1" {
		t.Fatalf("abrupt cut with floor %s allowed a second DENDRO watering: boot2=%s/%s at %s, total IRRIGATE=%s",
			floor.Format(time.RFC3339), act2, reason2, secondAt.Format(time.RFC3339), irrigateCount)
	}
}

// TestDendroMidnightControlAsiaKolkata proves that for 06:00 local shortly
// after UTC midnight (Asia/Kolkata UTC+5:30 -> 06:00 local = 00:30Z), an
// up-to-one-hour-old checkpoint on the previous UTC date (Dec 25 23:40Z) still
// suppresses the repeat because UTC dates are compared at actual check time
// (Dec 26 00:30Z), while the following legitimate day (Dec 27 06:00 local)
// still irrigates.
func TestDendroMidnightControlAsiaKolkata(t *testing.T) {
	loc := jstimezone.Location("Asia/Kolkata")
	if loc == nil {
		t.Fatal("Asia/Kolkata location unavailable")
	}
	b := dendroZoneSetup(t, "2026-12-26", "2026-12-26T00:00:00.000Z")

	// Boot 1: Dec 26 06:00 Asia/Kolkata = 2026-12-26T00:30:00Z.
	firstAt := nextDailyScheduleIn(dailyInstant("2026-12-25T23:40:00.000Z"), loc)
	if !firstAt.Equal(dailyInstant("2026-12-26T00:30:00.000Z")) {
		t.Fatalf("first check = %s, want 2026-12-26T00:30:00Z", firstAt.Format(time.RFC3339))
	}
	act1, reason1, trig1 := runDendroCheckAt(t, b, firstAt)
	if act1 != "IRRIGATE" || reason1 != "scheduler_dendro" || trig1 != "2026-12-26T00:30:00.000Z" {
		t.Fatalf("boot 1: %s/%s trig=%s", act1, reason1, trig1)
	}

	// Abrupt cut at 00:32Z -> checkpoint restores Dec 25 23:40Z (prior UTC date).
	// Next 06:00 Asia/Kolkata is still Dec 26 00:30Z -> same UTC date -> SKIP.
	boot2Floor := dailyInstant("2026-12-25T23:40:00.000Z")
	secondAt := nextDailyScheduleIn(boot2Floor, loc)
	if !secondAt.Equal(dailyInstant("2026-12-26T00:30:00.000Z")) {
		t.Fatalf("boot 2 check = %s, want 2026-12-26T00:30:00Z", secondAt.Format(time.RFC3339))
	}
	act2, reason2, trig2 := runDendroCheckAt(t, b, secondAt)
	if act2 != "SKIP" || reason2 != "clock_jump_backward_suppressed" || trig2 != trig1 {
		t.Fatalf("midnight control failed: %s/%s trig=%s", act2, reason2, trig2)
	}

	// Following legitimate day: Dec 27 06:00 Asia/Kolkata = 2026-12-27T00:30:00Z.
	dailyExec(t, b, `INSERT INTO zone_daily_recommendations(zone_id,date,irrigation_action,action_reasoning,computed_at)
		VALUES(1,'2026-12-27','maintain','Next day steady',?)`, "2026-12-27T00:00:00.000Z")
	thirdAt := nextDailyScheduleIn(secondAt, loc)
	if !thirdAt.Equal(dailyInstant("2026-12-27T00:30:00.000Z")) {
		t.Fatalf("next day check = %s, want 2026-12-27T00:30:00Z", thirdAt.Format(time.RFC3339))
	}
	act3, reason3, trig3 := runDendroCheckAt(t, b, thirdAt)
	if act3 != "IRRIGATE" || reason3 != "scheduler_dendro" || trig3 != "2026-12-27T00:30:00.000Z" {
		t.Fatalf("next legitimate day failed: %s/%s trig=%s", act3, reason3, trig3)
	}
	if n := jwrDB(t, b, "SELECT count(*) FROM irrigation_events WHERE action='IRRIGATE'"); n != "2" {
		t.Fatalf("expected 2 total IRRIGATE events across 2 days, got %s", n)
	}
	t.Logf("Asia/Kolkata control OK: Dec 26 00:30Z IRRIGATE, rollback to Dec 25 23:40Z -> Dec 26 00:30Z SKIP (%s), Dec 27 00:30Z IRRIGATE", reason2)
}
