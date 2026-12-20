package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"osi-edge/internal/jsvalue"
)

var policyTick = time.Date(2026, 1, 4, 6, 0, 0, 0, time.UTC)

const policyTickState = `INSERT OR REPLACE INTO irrigation_runtime_state(singleton_id,last_trusted_tick_at) VALUES(1,'2026-01-04T05:59:00.000Z')`
const policySoilFixture = `UPDATE irrigation_policies SET condition_json='{"kind":"SWT","threshold_kpa":40,"sources":[{"device_eui":"A840410000000002","channel":"swt_1"}]}'`
const policyProbe = `UPDATE devices SET type_id='KIWI_SENSOR' WHERE deveui='A840410000000002'`
const policySample = `INSERT INTO device_data(id,deveui,recorded_at,swt_1) VALUES(17,'A840410000000002','2026-01-04T05:45:00.000Z',40)`

func policyDueRig(t *testing.T, ready bool, more ...string) *editRig {
	t.Helper()
	sql := []string{membershipSWTPolicy, membershipSchedule, policyTickState, policyProbe, policySoilFixture}
	h := newEditRig(t, "1", append(sql, more...)...)
	if ready {
		policyCall(t, h, "retry-valve", policyTestRetry, 202)
		h.expect(t, "clear", 7)
		h.b.historyExec(t, "UPDATE valve_schedule_pushes SET state='ACKED'")
	}
	h.b.recordValve = func(string, string, []planPush) error {
		t.Fatal("stock worker attempted a valve operation")
		return nil
	}
	h.b.recordPolicy = func(policyIntent) jsvalue.Value { t.Fatal("unexpected notification"); return jsvalue.Nil() }
	return h
}

func policyTickCheck(t *testing.T, h *editRig, at time.Time, decisions int) policyDueSummary {
	t.Helper()
	s, err := h.b.runPolicyDue(context.Background(), at)
	if err != nil || !s.trusted || len(s.failures) > 0 || s.decided != decisions || s.skipped != decisions || s.dispatched+s.unknown+s.recovered != 0 {
		t.Fatal(s, err)
	}
	return s
}

func policyTickResult(t *testing.T, h *editRig, decision, reason string) jsvalue.Value {
	t.Helper()
	rows := policyCall(t, h, "decisions", "", 200).Get("decisions").List
	if len(rows) != 1 {
		t.Fatal(len(rows))
	}
	r := rows[0]
	jwrWant(t, r, `"SKIPPED"`, "state")
	jwrWant(t, r, `"`+decision+`"`, "decision")
	jwrWant(t, r, `"`+reason+`"`, "decision_reason")
	jwrWant(t, r, `"`+reason+`"`, "decision_evidence", "reason")
	jwrWant(t, r, "null", "command_id")
	return r.Get("decision_evidence")
}

func TestPolicyDueStock(t *testing.T) {
	h := policyDueRig(t, true, policySample)
	h.b.policyQualification = editQualified // editor-only injection
	outbox := jwrDB(t, h.b, "SELECT count(*) FROM sync_outbox")
	policyTickCheck(t, h, policyTick.Add(10*time.Minute), 1)
	e := policyTickResult(t, h, "SKIPPED", "qualification_unavailable")
	jwrWant(t, e, `"MET"`, "evaluation", "status")
	jwrWant(t, e, "false", "qualification", "qualified")
	jwrWant(t, e, "40", "evaluation", "value")
	jwrWant(t, editorGET(t, h), `"qualification_unavailable"`, "last_result", "decision_reason")
	h.b.historyExec(t, "DELETE FROM device_data")
	policyTickCheck(t, h, policyTick.Add(11*time.Minute), 0)
	policyTickResult(t, h, "SKIPPED", "qualification_unavailable")
	membershipRead(t, h.b, "SELECT count(*) FROM valve_actuation_expectations", "0")
	membershipRead(t, h.b, "SELECT count(*) FROM sync_outbox", outbox)
	membershipRead(t, h.b, "SELECT last_decided_due_at FROM irrigation_runtime_state", valveISO(policyTick))
}

func TestPolicyDueEvidence(t *testing.T) {
	h := policyDueRig(t, true, policySample,
		`INSERT INTO device_data(id,deveui,recorded_at,swt_1,swt_2) VALUES(18,'A840410000000002','2026-01-04T06:45:00+01:00',10,20),(19,'A840410000000002','2026-01-04T05:00:00Z',50,NULL),(20,'A840410000000002','2026-01-04T04:59:59Z',250,NULL)`,
		`UPDATE irrigation_policies SET condition_json=json_insert(condition_json,'$.sources[#]',json_object('device_eui','A840410000000002','channel','swt_2'))`)
	policyTickCheck(t, h, policyTick, 1)
	e := policyTickResult(t, h, "NOT_MET", "condition_not_met")
	jwrWant(t, e, "25", "evaluation", "value")
	jwrWant(t, e.Get("evaluation").Get("sources").List[0], "30", "mean")
}

func TestPolicyDueWatermark(t *testing.T) {
	h := policyDueRig(t, true, policySample,
		`INSERT INTO device_data(id,deveui,recorded_at,swt_1) VALUES(18,'A840410000000002','2026-01-04T05:45:00.000Z',100)`,
		`INSERT INTO watermark_readings(id,deveui,recorded_at,device_data_id,payload_hex,frame_status,ch1_status,ch2_status,conversion_version)
 VALUES(1,'A840410000000002','2026-01-04T05:45:00.000Z',18,'`+wmFrame+`','accepted','calibration_required','calibration_required','old')`)
	policyTickCheck(t, h, policyTick, 1)
	e := policyTickResult(t, h, "UNKNOWN", "sensor_unavailable")
	jwrWant(t, e, `"missing_evidence"`, "evaluation", "reason")
}

func TestPolicyDueVWC(t *testing.T) {
	for _, gate := range []string{"false", "true"} {
		h := policyDueRig(t, true,
			`UPDATE devices SET type_id='DRAGINO_SDI12',sdi12_probe_profile='GENERIC_VWC',sdi12_probe_status='manual',sdi12_value_count=2 WHERE deveui='A840410000000002'`,
			`UPDATE irrigation_policies SET condition_json='{"kind":"VWC","threshold_percent":20,"sources":[{"device_eui":"A840410000000002","channel":"vwc_2"}]}'`,
			`INSERT OR REPLACE INTO app_settings(key,value) VALUES('conditional_irrigation_vwc_enabled','`+gate+`')`,
			`INSERT INTO device_data(deveui,recorded_at,vwc_2) VALUES('A840410000000002','2026-01-04T05:55:00Z',18)`)
		policyTickCheck(t, h, policyTick, 1)
		if gate == "false" {
			policyTickResult(t, h, "SKIPPED", "vwc_condition_disabled")
		} else {
			policyTickResult(t, h, "SKIPPED", "qualification_unavailable")
		}
	}
}

func TestPolicyDueDendro(t *testing.T) {
	h := policyDueRig(t, true, `UPDATE irrigation_policies SET condition_json='`+editCondition+`'`,
		`INSERT INTO zone_daily_recommendations(zone_id,date,computed_at,recommendation_json) VALUES(11,'2026-01-04','2026-01-04T05:00:00Z','{"rawEvidence":{"analysis":{"usable_tree_count":2,"stress":"moderate"}},"rawDecision":{"action":"maintain_rain_suppression"}}')`)
	policyTickCheck(t, h, policyTick, 1)
	e := policyTickResult(t, h, "NOT_MET", "dendro_hold")
	jwrWant(t, e, `"moderate"`, "evaluation", "value")
}

func TestPolicyDueGates(t *testing.T) {
	for _, tc := range []struct{ reason, sql string }{
		{"plan_update_pending", ""},
		{"skip_today", "UPDATE valve_settings SET scheduler_status='SKIP_TODAY',skip_today_date='2026-01-04'"},
		{"scheduler_paused", "UPDATE valve_settings SET scheduler_status='DEACTIVATED'"},
		{"unexpected_watering", `UPDATE valve_settings SET conditional_control_json=json_set(conditional_control_json,'$.incident',json_object('state','OPEN','ended',json('false'),'incident_id','fixture','physical_run_reference','report'))`},
	} {
		h := policyDueRig(t, tc.sql != "")
		if tc.sql != "" {
			h.b.historyExec(t, tc.sql)
		}
		policyTickCheck(t, h, policyTick, 1)
		policyTickResult(t, h, "SKIPPED", tc.reason)
	}
}

func TestPolicyDueClock(t *testing.T) {
	h := policyDueRig(t, false, policySample)
	ctx := context.Background()
	// A recorder still needs the valve hook; the stock tick needs neither.
	h.b.recordValve = nil
	if _, err := h.b.runRecordedPolicyDue(ctx, policyTick, qualifiedRecorder(t)); err == nil {
		t.Fatal("recorder required")
	}
	h.b.recordValve = func(string, string, []planPush) error { return nil }
	h.b.historyExec(t, "UPDATE irrigation_runtime_state SET last_decided_due_at='2026-01-04T07:00:00Z'")
	if s, err := h.b.runPolicyDue(ctx, policyTick); err != nil || s.trusted || s.reason != "clock_untrusted_lower_bound" {
		t.Fatal(s, err)
	}
	h.b.historyExec(t, "UPDATE irrigation_runtime_state SET last_decided_due_at=NULL")
	h.b.historyExec(t, "UPDATE device_data SET recorded_at='2026-01-04T06:01:00Z'")
	if s, err := h.b.runPolicyDue(ctx, policyTick); err != nil || len(s.failures) != 1 {
		t.Fatal(s, err)
	}
	membershipRead(t, h.b, "SELECT count(*) FROM irrigation_occurrences", "0")
	membershipRead(t, h.b, "SELECT last_trusted_tick_at FROM irrigation_runtime_state", "2026-01-04T05:59:00.000Z")
	policyTickCheck(t, h, policyTick.Add(11*time.Minute), 1)
	policyTickResult(t, h, "SKIPPED", "missed_start")
}

func TestPolicyDueMultiValve(t *testing.T) {
	other := strings.NewReplacer("'conditional'", "'sibling'", membershipValve, membershipFree).Replace(membershipSchedule)
	h := policyDueRig(t, false, "UPDATE devices SET type_id='STREGA_VALVE',irrigation_zone_id=11 WHERE deveui='"+membershipFree+"'", other)
	list, err := discoverPolicyDue(context.Background(), h.b.db, policyTick, policyTick, time.Time{})
	if err != nil || len(list) != 2 || len(list[0].writers) != 2 || list[0].schedule != "conditional" {
		t.Fatal(list, err)
	}
	h.b.historyExec(t, `CREATE TRIGGER fail_sibling BEFORE UPDATE OF decision ON irrigation_occurrences WHEN NEW.schedule_uuid='sibling' BEGIN SELECT RAISE(ABORT,'fixture'); END`)
	s, err := h.b.runPolicyDue(context.Background(), policyTick)
	if err != nil || s.skipped != 1 || len(s.failures) != 1 {
		t.Fatal(s, err)
	}
	membershipRead(t, h.b, "SELECT schedule_uuid FROM irrigation_occurrences", "conditional")
	membershipRead(t, h.b, "SELECT last_trusted_tick_at FROM irrigation_runtime_state", "2026-01-04T05:59:00.000Z")
	h.b.historyExec(t, "DROP TRIGGER fail_sibling")
	policyTickCheck(t, h, policyTick, 1)
	membershipRead(t, h.b, "SELECT count(*) FROM irrigation_occurrences WHERE state='SKIPPED'", "2")
}

func TestPolicyDueDurable(t *testing.T) {
	for _, state := range []string{"PENDING", "CLAIMED", "RESERVED", "ATTEMPTED"} {
		h := policyDueRig(t, false, `UPDATE irrigation_policies SET enabled=0`,
			`INSERT INTO irrigation_occurrences(schedule_uuid,local_date,local_time,policy_uuid,zone_uuid,device_eui,due_at,state,policy_sync_version,schedule_sync_version)
 SELECT 'conditional','2025-12-30','06:00',policy_uuid,zone_uuid,'A840410000000001','2025-12-30T06:00:00Z','`+state+`',1,1 FROM irrigation_policies`)
		if state == "PENDING" || state == "CLAIMED" {
			policyTickCheck(t, h, policyTick, 1)
			policyTickResult(t, h, "SKIPPED", "scope_lost")
		} else {
			s := policyTickCheck(t, h, policyTick, 0)
			if s.deferred != 1 {
				t.Fatal(s)
			}
			membershipRead(t, h.b, "SELECT last_trusted_tick_at FROM irrigation_runtime_state", "2026-01-04T05:59:00.000Z")
			membershipRead(t, h.b, "SELECT state FROM irrigation_occurrences", state)
		}
	}
}

func TestPolicyDueRecheck(t *testing.T) {
	for _, tc := range []struct{ sql, reason string }{
		{"UPDATE valve_schedules SET sync_version=sync_version+1", "revision_conflict"},
		{"UPDATE devices SET irrigation_zone_id=12 WHERE type_id='STREGA_VALVE'", "scope_lost"},
	} {
		h := policyDueRig(t, false)
		ctx := context.Background()
		list, err := discoverPolicyDue(ctx, h.b.db, policyTick, policyTick, time.Time{})
		if err != nil || len(list) != 1 {
			t.Fatal(list, err)
		}
		h.b.historyExec(t, tc.sql)
		h.b.writes.RLock()
		result, err := h.b.preparePolicyDue(ctx, list[0], policyTick)
		h.b.writes.RUnlock()
		if err != nil || result != "skipped" {
			t.Fatal(result, err)
		}
		policyTickResult(t, h, "SKIPPED", tc.reason)
	}
}

func TestPolicyDueCalendar(t *testing.T) {
	h := policyDueRig(t, false, `UPDATE irrigation_policies SET timezone='Europe/Zurich'`, `UPDATE valve_schedules SET timezone='Europe/Zurich',start_time='02:30'`)
	for _, tc := range []struct {
		date string
		want int
	}{
		{"2026-03-29T01:30:00Z", 0}, {"2026-10-25T01:30:00Z", 1},
	} {
		now, err := time.Parse(time.RFC3339, tc.date)
		if err != nil {
			t.Fatal(err)
		}
		list, err := discoverPolicyDue(context.Background(), h.b.db, now, now.Add(-2*time.Hour), time.Time{})
		if err != nil || len(list) != tc.want || tc.want == 1 && valveISO(list[0].at) != "2026-10-25T00:30:00.000Z" {
			t.Fatal(list, err)
		}
	}
	h.b.historyExec(t, "UPDATE valve_schedules SET effective_from='2026-10-25T00:30:00Z'")
	now := time.Date(2026, 10, 25, 1, 30, 0, 0, time.UTC)
	list, err := discoverPolicyDue(context.Background(), h.b.db, now, now.Add(-2*time.Hour), time.Time{})
	if err != nil || len(list) != 0 {
		t.Fatal(list, err)
	}
}

func TestPolicyDueConcurrent(t *testing.T) {
	h := policyDueRig(t, false)
	start := make(chan struct{})
	type outcome struct {
		s   policyDueSummary
		err error
	}
	done := make(chan outcome, 2)
	for i := 0; i < 2; i++ {
		go func() { <-start; s, err := h.b.runPolicyDue(context.Background(), policyTick); done <- outcome{s, err} }()
	}
	close(start)
	a, b := <-done, <-done
	if a.err != nil || b.err != nil || len(a.s.failures)+len(b.s.failures) != 0 || a.s.skipped+b.s.skipped != 1 {
		t.Fatal(a, b)
	}
	policyTickResult(t, h, "SKIPPED", "plan_update_pending")
	if writerTail(&h.b.valves, membershipValve) != nil {
		t.Fatal("writer leaked")
	}
}

func TestPolicyDueClaimReplay(t *testing.T) {
	h := policyDueRig(t, false, `INSERT INTO irrigation_occurrences(schedule_uuid,local_date,local_time,policy_uuid,zone_uuid,device_eui,due_at,state,policy_sync_version,schedule_sync_version)
 SELECT s.schedule_uuid,'2025-12-30','06:00',p.policy_uuid,p.zone_uuid,s.device_eui,'2025-12-30T06:00:00Z','PENDING',p.sync_version,s.sync_version FROM irrigation_policies p JOIN valve_schedules s ON s.condition_policy_uuid=p.policy_uuid`)
	// The older durable owner is still reached after a missed audit window.
	h.b.historyExec(t, "UPDATE valve_schedules SET effective_from='2026-01-04T06:00:00Z'")
	h.b.historyExec(t, "UPDATE irrigation_occurrences SET schedule_sync_version=(SELECT sync_version FROM valve_schedules)")
	policyTickCheck(t, h, policyTick, 1)
	policyTickResult(t, h, "SKIPPED", "missed_start")
	h.b.historyExec(t, "UPDATE irrigation_occurrences SET state='CLAIMED',decision=NULL,decision_at=NULL,decision_reason=NULL,decision_evidence_json=NULL")
	s := policyTickCheck(t, h, policyTick, 0)
	if s.processed != 1 {
		t.Fatal(s)
	}
	membershipRead(t, h.b, "SELECT state FROM irrigation_occurrences", "CLAIMED")
}
