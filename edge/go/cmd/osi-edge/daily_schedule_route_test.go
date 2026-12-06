package main

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"osi-edge/internal/auth"
	"osi-edge/internal/jsvalue"
)

// Review confirm-A N1: routes.js authorizeAfterWriters repeats
// assertFreshRole, canMutate and assertFreshZoneAccess inside the lifecycle
// writer in scoped mode. A role, account or grant change that lands after
// dailyScheduleScope must refuse the write; the harness cannot interleave a
// request between the two checks, so this calls the writer-side check on the
// state such a change leaves.
func TestAuthorizeLegacyScheduleWriteRechecksScope(t *testing.T) {
	ctx := context.Background()
	db, err := openDB(copySeed(t, t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	_, err = db.Exec(`
		INSERT INTO users(id,username,password_hash,created_at,user_uuid,role) VALUES
			(1,'farmer','x','2026-11-23T06:00:00.000Z','aaaaaaaa-0000-4000-8000-000000000001','admin'),
			(2,'other','x','2026-11-23T06:00:00.000Z','aaaaaaaa-0000-4000-8000-000000000002','admin');
		INSERT INTO irrigation_zones(id,name,user_id,zone_uuid) VALUES
			(1,'Owned',1,'bbbbbbbb-0000-4000-8000-000000000001'),
			(2,'Foreign',2,'bbbbbbbb-0000-4000-8000-000000000002');`)
	if err != nil {
		t.Fatal(err)
	}
	check := func(zone float64, scoped bool) error {
		conn, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		return authorizeLegacyScheduleWrite(ctx, conn, 1, " farmer ", zone, scoped)
	}
	refusal := func(err error) string {
		var r *scheduleError
		if !errors.As(err, &r) {
			return fmt.Sprintf("not a refusal: %v", err)
		}
		return fmt.Sprintf("%s %s %d", r.code, r.message, r.status)
	}
	if err := check(1, true); err != nil {
		t.Fatalf("owned zone, admin: %v", err)
	}
	if got, want := refusal(check(2, true)), "lifecycle_error zone not found 404"; got != want {
		t.Errorf("foreign zone, scoped: got %q, want %q", got, want)
	}
	exec := func(statement string) {
		if _, err := db.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO user_zone_assignments(assignment_uuid,user_uuid,zone_uuid,created_at,updated_at)
		VALUES ('cccccccc-0000-4000-8000-000000000001','aaaaaaaa-0000-4000-8000-000000000001','bbbbbbbb-0000-4000-8000-000000000002','2026-11-23T06:00:00.000Z','2026-11-23T06:00:00.000Z')`)
	if err := check(2, true); err != nil {
		t.Fatalf("granted zone: %v", err)
	}
	exec(`UPDATE user_zone_assignments SET deleted_at='2026-11-23T07:00:00.000Z'`)
	if got, want := refusal(check(2, true)), "lifecycle_error zone not found 404"; got != want {
		t.Errorf("grant revoked: got %q, want %q", got, want)
	}
	exec(`UPDATE users SET role='viewer' WHERE id=1`)
	if got, want := refusal(check(1, true)), "lifecycle_error insufficient role 403"; got != want {
		t.Errorf("role lowered: got %q, want %q", got, want)
	}
	if err := check(1, false); err != nil {
		t.Errorf("role lowered, legacy mode checks ownership only: %v", err)
	}
	exec(`UPDATE users SET role='admin', disabled_at='2026-11-23T07:00:00.000Z' WHERE id=1`)
	if got, want := refusal(check(1, true)), "lifecycle_error account disabled 403"; got != want {
		t.Errorf("account disabled: got %q, want %q", got, want)
	}
}

func TestDailyScheduleSaveAndPauseWaitForZoneValve(t *testing.T) {
	for _, mode := range []string{"save", "policy pause"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			db, err := openDB(copySeed(t, t.TempDir()))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			seed := func(sql string) {
				t.Helper()
				if _, err := db.Exec(sql); err != nil {
					t.Fatal(err)
				}
			}
			seed(`
				INSERT INTO users(id,username,password_hash,created_at,user_uuid,role)
				VALUES (1,'farmer','x','2026-11-23','user-test','admin');
				INSERT INTO irrigation_zones(id,name,user_id,zone_uuid)
				VALUES (1,'Owned',1,'zone-test');
				INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,created_at,updated_at)
				VALUES ('` + writerTestA + `','A','STREGA_VALVE',1,1,'2026-11-23','2026-11-23');
			`)
			patch, err := jsvalue.Parse([]byte(`{"trigger_metric":"SWT_1","threshold_kpa":30,"enabled":` + fmt.Sprint(mode == "save") + `}`))
			if err != nil {
				t.Fatal(err)
			}
			query := "SELECT count(*) FROM irrigation_schedules"
			before, after := 0, 1
			if mode == "policy pause" {
				seed(`INSERT INTO irrigation_policies(policy_uuid,zone_uuid,condition_json,timezone)
					VALUES ('policy-test','zone-test','{}','UTC')`)
				query = "SELECT enabled FROM irrigation_policies WHERE policy_uuid='policy-test'"
				before, after = 1, 0
			}
			check := func(want int) {
				t.Helper()
				var got int
				if err := db.QueryRowContext(ctx, query).Scan(&got); err != nil || got != want {
					t.Fatalf("%s: got %d want %d, error %v", mode, got, want, err)
				}
			}

			b := &backend{db: db}
			session := auth.Session{UserID: 1, Username: jsvalue.Str("farmer")}
			release := mustLockValve(t, &b.valves, writerTestA)
			wait, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
			_, blockedErr := b.writeDailySchedule(wait, "1", session, false, patch)
			cancel()
			check(before)
			release()
			if !errors.Is(blockedErr, context.DeadlineExceeded) {
				t.Fatalf("%s changed or returned while holding the valve: %v", mode, blockedErr)
			}
			if _, err := b.writeDailySchedule(ctx, "1", session, false, patch); err != nil {
				t.Fatal(err)
			}
			check(after)
		})
	}
}
