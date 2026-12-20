package main

import (
	"bytes"
	"errors"
	"testing"
	"time"

	"osi-edge/internal/auth"
	"osi-edge/internal/jsvalue"
)

const disablePath = "/api/irrigation-zones/schedules/disable-all"
const disableSchedules = `INSERT INTO irrigation_schedules(irrigation_zone_id,trigger_metric,threshold_kpa) VALUES (11,'SWT_AVG',40),(12,'SWT_AVG',45),(13,'SWT_AVG',50)`
const disableGrant = `INSERT INTO user_zone_assignments(assignment_uuid,user_uuid,zone_uuid,created_at) VALUES('other-north','other-account','11111111-1111-4111-8111-111111111111','2026-01-01')`
const disableState = `SELECT group_concat(enabled||':'||sync_version) FROM (SELECT enabled,sync_version FROM irrigation_schedules ORDER BY irrigation_zone_id)`

func noDisableClear(t *testing.T, b *backend) {
	t.Helper()
	b.recordValve = func(string, string, []planPush) error { t.Fatal("unexpected clear"); return nil }
}

func TestDisableAllSelection(t *testing.T) {
	for _, scoped := range []string{"", "1"} {
		b := membershipBackend(t, scoped, disableSchedules, disableGrant, "UPDATE users SET role='admin' WHERE id=2", membershipLinked)
		noDisableClear(t, b)
		token := historySessionToken(t, 2, "other")
		want, count := "1:1,1:1,0:2", "1"
		if scoped == "1" {
			want, count = "0:2,1:1,0:2", "2"
		}
		membershipExpect(t, membershipCall(b, "POST", disablePath, token, ""), 200, `{"disabledSchedules":`+count+"}")
		membershipRead(t, b, disableState, want)
		membershipExpect(t, membershipCall(b, "POST", disablePath, token, ""), 200, `{"disabledSchedules":0}`)
		membershipRead(t, b, disableState, want)
		membershipRead(t, b, `SELECT COUNT(*) FROM sync_outbox WHERE op='SCHEDULE_UPSERTED' AND sync_version=2 AND json_extract(payload_json,'$.enabled')=0 AND aggregate_key=json_extract(payload_json,'$.zone_uuid')`, count)
		w := membershipCall(b, "GET", "/api/irrigation-zones", token, "")
		membershipExpect(t, w, 200, "")
		// W1/P1 scopes writes. The scoped list still includes untouched zones.
		expected := map[float64]bool{13: false}
		if scoped == "1" {
			expected[11] = false
			expected[12] = true
		}
		zones, err := jsvalue.Parse(w.Body.Bytes())
		if err != nil || zones.Kind != jsvalue.Array || len(zones.List) != len(expected) {
			t.Fatalf("zone list %s: %v", w.Body.String(), err)
		}
		for _, zone := range zones.List {
			id := zone.Get("id")
			enabled := zone.Get("schedule").Get("enabled")
			value, ok := expected[id.Num]
			if id.Kind != jsvalue.Number || !ok || enabled.Kind != jsvalue.Boolean || enabled.Bool != value {
				t.Fatalf("unexpected zone or schedule in %s", w.Body.String())
			}
			delete(expected, id.Num)
		}
	}
}

func TestDisableAllGuards(t *testing.T) {
	b := membershipBackend(t, "1", disableSchedules, membershipLinked)
	token := historySessionToken(t, 3, "viewer")
	// The stock route needs no recorder; the prepared clears wait for the valve tick.
	membershipExpect(t, membershipCall(b, "POST", disablePath, token, ""), 403, `{"message":"Forbidden"}`)
	noDisableClear(t, b)
	membershipExpect(t, membershipCall(b, "POST", disablePath, "", ""), 401, "")
	membershipExpect(t, membershipCall(b, "POST", disablePath, token, ""), 403, `{"message":"Forbidden"}`)
	b.historyExec(t, "UPDATE users SET role='researcher' WHERE id=3")
	b.historyExec(t, "UPDATE user_zone_assignments SET deleted_at='2026-01-02'")
	membershipExpect(t, membershipCall(b, "POST", disablePath, token, ""), 200, `{"disabledSchedules":0}`)
	b.historyExec(t, "UPDATE sync_link_state SET link_attempt_json='{}'")
	membershipExpect(t, membershipCall(b, "POST", disablePath, historySessionToken(t, 1, "farmer"), ""), 409, "")
	membershipRead(t, b, disableState, "1:1,1:1,1:1")
}

func TestDisableAllTombstones(t *testing.T) {
	b := membershipBackend(t, "", disableSchedules, "UPDATE irrigation_zones SET deleted_at='2026-01-02' WHERE id=11", "UPDATE irrigation_schedules SET deleted_at='2026-01-02' WHERE irrigation_zone_id=12", membershipLinked)
	noDisableClear(t, b)
	membershipExpect(t, membershipCall(b, "POST", disablePath, historySessionToken(t, 1, "farmer"), ""), 200, `{"disabledSchedules":0}`)
	membershipRead(t, b, "SELECT sum(enabled) FROM irrigation_schedules", "3")
	membershipRead(t, b, "SELECT count(*) FROM sync_outbox WHERE op='SCHEDULE_UPSERTED'", "0")
}

func TestDisableAllLifecycle(t *testing.T) {
	for _, policyOnly := range []bool{true, false} {
		fixtures := []string{membershipSWTPolicy, membershipSchedule, membershipOccurrence, disableSchedules,
			"UPDATE devices SET type_id='STREGA_VALVE',irrigation_zone_id=12 WHERE deveui='A840410000000004'"}
		if policyOnly {
			fixtures = append(fixtures, "DELETE FROM irrigation_schedules WHERE irrigation_zone_id=11")
		}
		b := membershipBackend(t, "1", append(fixtures, membershipLinked)...)
		calls := 0
		b.recordValve = func(eui, action string, frames []planPush) error {
			calls++
			if eui != membershipValve || action != "lifecycle_clear" || len(frames) != 7 {
				t.Fatalf("clear %s %s %d", eui, action, len(frames))
			}
			for i, f := range frames {
				if f.port != uint32(14+i) || !bytes.Equal(f.data, bytes.Repeat([]byte{255}, 24)) {
					t.Fatalf("clear frame %d", i)
				}
			}
			if writerTail(&b.valves, membershipValve) == nil || writerTail(&b.valves, membershipFree) == nil {
				t.Fatal("missing multi-zone reservation")
			}
			membershipRead(t, b, "SELECT COUNT(*) FROM valve_schedule_pushes WHERE state='QUEUED'", "7")
			return errors.New("recorder unavailable")
		}
		token := historySessionToken(t, 1, "farmer")
		membershipExpect(t, membershipCall(b, "POST", disablePath, token, ""), 202, `{"disabledSchedules":2}`)
		membershipRead(t, b, "SELECT enabled||':'||sync_version FROM irrigation_policies", "0:2")
		membershipRead(t, b, "SELECT state||':'||decision_reason FROM irrigation_occurrences", "SKIPPED:disable_all")
		membershipRead(t, b, "SELECT enabled||':'||(deleted_at IS NULL) FROM valve_schedules WHERE schedule_uuid='conditional'", "1:1")
		membershipRead(t, b, "SELECT json_extract(conditional_control_json,'$.mode') FROM valve_settings WHERE device_eui='A840410000000001'", "LIFECYCLE_CLEAR")
		membershipRead(t, b, "SELECT sum(enabled) FROM irrigation_schedules", "1")
		membershipExpect(t, membershipCall(b, "POST", disablePath, token, ""), 202, `{"disabledSchedules":0}`)
		membershipRead(t, b, "SELECT COUNT(*) FROM valve_schedule_pushes WHERE state='SUPERSEDED'", "7")
		if calls != 2 || writerTail(&b.valves, membershipValve) != nil || writerTail(&b.valves, membershipFree) != nil {
			t.Fatal("recording or writer release")
		}
	}
}

func TestDisableAllFreshAccess(t *testing.T) {
	for _, tc := range []struct {
		change string
		status int
	}{
		{"UPDATE user_zone_assignments SET deleted_at='2026-01-02' WHERE assignment_uuid='other-north'", 404},
		{"UPDATE users SET role='viewer' WHERE id=2", 403},
		{"UPDATE irrigation_zones SET deleted_at='2026-01-02' WHERE id=11", 404},
		{"UPDATE users SET username='changed' WHERE id=2", 401},
	} {
		b := membershipBackend(t, "1", disableSchedules, disableGrant, membershipSWTPolicy, membershipSchedule, membershipLinked)
		noDisableClear(t, b)
		ctx := t.Context()
		s := disableSelection{actor: auth.Session{UserID: 2, Username: jsvalue.Str("other")}, scoped: true}
		if err := s.selectZones(ctx, b.db); err != nil || len(s.ids) != 2 {
			t.Fatalf("selection %v %v", s.ids, err)
		}
		_, held, err := s.discover(ctx, b.db, false)
		if err != nil {
			t.Fatal(err)
		}
		b.historyExec(t, tc.change)
		before := membershipUnchanged(t, b)
		b.writes.RLock()
		_, _, err = b.disableWithWriters(ctx, s, held, time.Now())
		b.writes.RUnlock()
		var refusal *scheduleError
		if !errors.As(err, &refusal) || refusal.status != tc.status || membershipUnchanged(t, b) != before {
			t.Fatalf("fresh check %s %v", tc.change, err)
		}
		membershipRead(t, b, disableState, "1:1,1:1,1:1")
	}
}

func TestDisableAllRollback(t *testing.T) {
	for _, table := range []string{"sync_outbox", "valve_schedule_pushes"} {
		b := membershipBackend(t, "1", disableSchedules, membershipSWTPolicy, membershipSchedule, membershipOccurrence, membershipLinked,
			"CREATE TRIGGER stop_disable BEFORE INSERT ON "+table+" BEGIN SELECT RAISE(ABORT,'synthetic failure'); END")
		noDisableClear(t, b)
		before := membershipUnchanged(t, b)
		membershipExpect(t, membershipCall(b, "POST", disablePath, historySessionToken(t, 1, "farmer"), ""), 500, "")
		if membershipUnchanged(t, b) != before || writerTail(&b.valves, membershipValve) != nil {
			t.Fatal("failed transaction leaked state")
		}
		membershipRead(t, b, disableState, "1:1,1:1,1:1")
	}
}

func TestDisableAllWriterDrift(t *testing.T) {
	b := membershipBackend(t, "", disableSchedules, membershipLinked)
	noDisableClear(t, b)
	ctx := t.Context()
	s := disableSelection{actor: auth.Session{UserID: 1, Username: jsvalue.Str("farmer")}}
	if err := s.selectZones(ctx, b.db); err != nil {
		t.Fatal(err)
	}
	b.writes.RLock()
	defer b.writes.RUnlock()
	_, _, err := b.disableWithWriters(ctx, s, nil, time.Now())
	var drift *membershipDrift
	if !errors.As(err, &drift) {
		t.Fatal(err)
	}
	membershipRead(t, b, disableState, "1:1,1:1,1:1")
	n, pending, err := b.disableWithWriters(ctx, s, drift.required, time.Now())
	if err != nil || n != 2 || pending {
		t.Fatalf("retry %d %v %v", n, pending, err)
	}
}

func TestDisableAllMixedAuthority(t *testing.T) {
	b := membershipBackend(t, "", membershipSWTPolicy, membershipSchedule, `INSERT INTO valve_schedules(schedule_uuid,device_eui,kind,weekdays_mask,start_time,
 duration_minutes,timezone) VALUES('fixed','A840410000000001','WEEKLY',1,'07:00',10,'UTC')`, membershipLinked)
	noDisableClear(t, b)
	membershipExpect(t, membershipCall(b, "POST", disablePath, historySessionToken(t, 1, "farmer"), ""), 200, `{"disabledSchedules":1}`)
	membershipRead(t, b, "SELECT COUNT(*) FROM valve_schedules WHERE enabled=1 AND deleted_at IS NULL", "2")
	membershipRead(t, b, "SELECT COUNT(*) FROM valve_schedule_pushes", "0")
	membershipRead(t, b, "SELECT enabled FROM irrigation_policies", "0")
}

func TestDisableAllPostWriteDrift(t *testing.T) {
	b := membershipBackend(t, "1", disableSchedules, membershipLinked, `CREATE TRIGGER add_writer AFTER UPDATE ON irrigation_schedules
 BEGIN UPDATE devices SET type_id='STREGA_VALVE',irrigation_zone_id=12 WHERE deveui='A840410000000004'; END`)
	noDisableClear(t, b)
	before := membershipUnchanged(t, b)
	membershipExpect(t, membershipCall(b, "POST", disablePath, historySessionToken(t, 1, "farmer"), ""), 409, "")
	membershipRead(t, b, disableState, "1:1,1:1,1:1")
	if membershipUnchanged(t, b) != before {
		t.Fatal("writer drift committed a partial selection")
	}
}
