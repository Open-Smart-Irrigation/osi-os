package main

import (
	"strings"
	"testing"
	"time"

	"osi-edge/internal/jsvalue"
)

const editorPath = "/api/irrigation-zones/11/irrigation-policy"

func editorGET(t *testing.T, h *editRig) jsvalue.Value {
	t.Helper()
	w := membershipCall(h.b, "GET", editorPath, h.token, "")
	membershipExpect(t, w, 200, "")
	v, err := jsvalue.Parse(w.Body.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestPolicyEditorAccess(t *testing.T) {
	for _, scoped := range []string{"", "1"} {
		h := newEditRig(t, scoped)
		before := membershipUnchanged(t, h.b)
		v := editorGET(t, h)
		jwrWant(t, v, "11", "zone", "id")
		for _, key := range []string{"policy", "last_result", "next_check", "inactive_reason"} {
			jwrWant(t, v, "null", key)
		}
		jwrWant(t, v, "[]", "valves")
		jwrWant(t, v, `{"qualified":false,"identity":null,"margin_seconds":null,"reason":"qualification_unavailable"}`, "qualification")
		if len(v.Get("eligible_sources").List) != 10 {
			t.Fatal("creation options")
		}
		other, viewer := 403, 403
		if scoped == "1" {
			other, viewer = 404, 200
		}
		for token, status := range map[string]int{"": 401, historySessionToken(t, 2, "other"): other, historySessionToken(t, 3, "viewer"): viewer} {
			membershipExpect(t, membershipCall(h.b, "GET", editorPath, token, ""), status, "")
		}
		membershipExpect(t, membershipCall(h.b, "GET", strings.Replace(editorPath, "/11/", "/"+policyTestNorth+"/", 1), h.token, ""), 200, "")
		// The stock route serves the editor without a recorder.
		h.b.recordValve = nil
		for _, m := range []string{"GET", "OPTIONS"} {
			membershipExpect(t, membershipCall(h.b, m, editorPath, h.token, ""), 200, "")
		}
		if before != membershipUnchanged(t, h.b) || len(h.log) != 0 {
			t.Fatal("editor side effect")
		}
	}
}

func TestPolicyEditorQualification(t *testing.T) {
	h := newEditRig(t, "1", membershipSWTPolicy, membershipSchedule, editOnce, strings.Replace(editWeekly, editID, "other-weekly", 1))
	h.b.policyQualification = func(v jsvalue.Value) jsvalue.Value {
		jwrWant(t, v, "11", "zone", "id")
		jwrWant(t, v, `["A840410000000001"]`, "valve_euis")
		if len(v.Get("schedules").List) != 3 {
			t.Fatal("provider schedule set")
		}
		result, _ := jsvalue.Parse([]byte(`{"qualified":true,"identity":" synthetic ","margin_seconds":0}`))
		return result
	}
	v := editorGET(t, h)
	jwrWant(t, v, `{"qualified":true,"identity":"synthetic","margin_seconds":0}`, "qualification")
	if len(v.Get("schedules").List) != 2 {
		t.Fatal("policy + once schedules")
	}
	h.b.policyQualification = func(jsvalue.Value) jsvalue.Value {
		r, _ := jsvalue.Parse([]byte(`{"qualified":true,"identity":"x","margin_seconds":-1,"reason":"invalid"}`))
		return r
	}
	jwrWant(t, editorGET(t, h), `"invalid"`, "qualification", "reason")
	h.b.policyQualification = func(jsvalue.Value) jsvalue.Value { panic("synthetic") }
	jwrWant(t, editorGET(t, h), `"qualification_error"`, "qualification", "reason")
}

func TestPolicyEditorHealth(t *testing.T) {
	h := newEditRig(t, "", membershipSWTPolicy,
		"UPDATE devices SET irrigation_zone_id=11 WHERE deveui='"+membershipFree+"'",
		"UPDATE devices SET chameleon_enabled=1 WHERE deveui='"+membershipSensor+"'",
		`INSERT INTO chameleon_readings(deveui,recorded_at,payload_version,calibration_status,ch2_open) VALUES('A840410000000002','2025-01-01 00:00:00',2,'calibrated',1),('A840410000000002','2999-01-01 00:00:00',3,'calibrated',0)`)
	v := editorGET(t, h)
	rows := v.Get("eligible_sources").List
	if len(rows) != 12 {
		t.Fatal("SWT channels", len(rows))
	}
	jwrWant(t, rows[3], "true", "eligible")
	jwrWant(t, rows[4], `"sensor_fault"`, "reason")
	jwrWant(t, rows[9], "true", "eligible")
	jwrWant(t, rows[11], `"channel_not_declared"`, "reason")
	h.b.historyExec(t, "UPDATE chameleon_readings SET recorded_at='broken' WHERE payload_version=3")
	jwrWant(t, editorGET(t, h).Get("eligible_sources").List[3], `"invalid_health_timestamp"`, "reason")
}

func TestPolicyEditorVWC(t *testing.T) {
	h := newEditRig(t, "1", membershipSWTPolicy,
		`UPDATE irrigation_policies SET condition_json='{"kind":"VWC"}'`,
		`UPDATE devices SET type_id='DRAGINO_SDI12',sdi12_probe_profile='GENERIC_VWC',sdi12_probe_status='manual',sdi12_value_count=2 WHERE deveui='A840410000000002'`,
		"INSERT OR REPLACE INTO app_settings(key,value) VALUES('conditional_irrigation_vwc_enabled','0')")
	v := editorGET(t, h)
	jwrWant(t, v, `"vwc_condition_disabled"`, "inactive_reason")
	jwrWant(t, v, "[]", "source_choices", "VWC")
	if len(v.Get("eligible_sources").List) != 2 {
		t.Fatal("current commissioned options")
	}
	h.b.historyExec(t, "UPDATE app_settings SET value=' YeS ' WHERE key='conditional_irrigation_vwc_enabled'")
	v = editorGET(t, h)
	jwrWant(t, v, "null", "inactive_reason")
	choices := v.Get("source_choices").Get("VWC").List
	if len(choices) != 10 {
		t.Fatal("VWC slots")
	}
	jwrWant(t, choices[1], "true", "eligible")
	jwrWant(t, choices[2], `"channel_not_commissioned"`, "reason")
	h.b.historyExec(t, "UPDATE devices SET sdi12_probe_profile='IMKO_PICO64' WHERE type_id='DRAGINO_SDI12'")
	jwrWant(t, editorGET(t, h), "[]", "eligible_sources")
}

func TestPolicyEditorDendro(t *testing.T) {
	h := newEditRig(t, "1", membershipSWTPolicy, `UPDATE irrigation_policies SET condition_json='{"kind":"DENDRO"}'`,
		`INSERT INTO zone_daily_recommendations(zone_id,date,computed_at,recommendation_json) VALUES(11,'2026-01-01',datetime('now','-1 hour'),'{"rawEvidence":{"version":3},"rawDecision":{"computed_at":"sample"}}')`)
	option := func() jsvalue.Value { return editorGET(t, h).Get("eligible_sources").List[0] }
	jwrWant(t, option(), `[{"kind":"DENDRO","version":3,"computed_at":"sample"}]`, "sources")
	h.b.historyExec(t, `INSERT INTO zone_daily_recommendations(zone_id,date,computed_at,recommendation_json) VALUES(11,'2026-01-02',datetime('now','-1 minute'),'{}')`)
	jwrWant(t, option(), `"dendro_raw_evidence_missing"`, "reason")
	h.b.historyExec(t, "UPDATE zone_daily_recommendations SET computed_at=datetime('now','-37 hours')")
	jwrWant(t, option(), `"dendro_evidence_missing"`, "reason")
}

func TestPolicyEditorPreview(t *testing.T) {
	v, _ := jsvalue.Parse([]byte(`{"policy_uuid":"p","timezone":"Europe/Zurich","enabled":true}`))
	s, _ := jsvalue.Parse([]byte(`{"condition_policy_uuid":"p","kind":"WEEKLY","enabled":1,"deleted_at":null,"weekdays_mask":1,"start_time":"02:30"}`))
	check := func(start, want string) {
		t.Helper()
		now, err := time.Parse(time.RFC3339, start)
		if err != nil {
			t.Fatal(err)
		}
		if got := policyNextCheck(v, []jsvalue.Value{s}, now).MustString(); got != want {
			t.Fatalf("%s got %s want %s", start, got, want)
		}
	}
	check("2026-03-29T00:00:00Z", "2026-04-05T00:30:00.000Z")
	check("2026-10-25T00:30:00Z", "2026-10-25T00:30:00.000Z")
	check("2026-10-25T00:31:00Z", "2026-11-01T01:30:00.000Z")
	s.Set(jsvalue.Property("effective_from", jsvalue.Str("2026-10-25 00:30:00")))
	check("2024-01-01T00:00:00Z", "2026-11-01T01:30:00.000Z")
	s.Set(jsvalue.Property("effective_from", jsvalue.Str("invalid")))
	check("2026-01-01T00:00:00Z", "null")
	s.Set(jsvalue.Property("effective_from", jsvalue.Nil()))
	v.Set(jsvalue.Property("timezone", jsvalue.Str("Invalid/Zone")))
	check("2026-01-01T00:00:00Z", "null")
}

func TestPolicyEditorOperations(t *testing.T) {
	h := newEditRig(t, "1", membershipSWTPolicy, membershipSchedule, membershipOccurrence, `UPDATE irrigation_occurrences SET decision_evidence_json='{"reading":30}'`)
	v := editorGET(t, h)
	jwrWant(t, v, "true", "policy", "enabled")
	if v.Get("next_check").Kind != jsvalue.String {
		t.Fatal("no weekly preview")
	}
	decisions := policyCall(t, h, "decisions", "", 200)
	jwrWant(t, v, jwrJSON(t, decisions.Get("decisions").List[0], "decision_evidence"), "last_result", "decision_evidence")
	membershipRead(t, h.b, "SELECT count(*) FROM irrigation_occurrences", "1")
	policyCall(t, h, "pause", "{}", 200)
	v = editorGET(t, h)
	jwrWant(t, v, "null", "next_check")
	jwrWant(t, v, "false", "policy", "enabled")
	jwrWant(t, v, "2", "policy", "sync_version")
	if len(h.log) != 0 {
		t.Fatal("unexpected valve intent")
	}
}

func TestPolicyEditorReadiness(t *testing.T) {
	h := newEditRig(t, "1", membershipSWTPolicy, membershipSchedule)
	valve := func() jsvalue.Value { return editorGET(t, h).Get("valves").List[0] }
	jwrWant(t, valve(), `"no_current_revision"`, "readiness", "reason")
	retry := policyCall(t, h, "retry-valve", policyTestRetry, 202)
	h.expect(t, "clear", 7)
	pending := valve()
	jwrWant(t, pending, jwrJSON(t, retry, "required_push_ids"), "readiness", "missing_push_ids")
	jwrWant(t, pending, `"awaiting_clear_ack"`, "readiness", "reason")
	h.b.historyExec(t, "UPDATE valve_schedule_pushes SET state='ACKED'")
	outbox := jwrDB(t, h.b, "SELECT count(*) FROM sync_outbox")
	ready := valve()
	jwrWant(t, ready, `"PENDING"`, "control", "readiness", "state")
	jwrWant(t, ready, "true", "readiness", "persisted")
	jwrWant(t, valve(), `"READY"`, "control", "readiness", "state")
	membershipRead(t, h.b, "SELECT count(*) FROM sync_outbox", outbox)
	if len(h.log) != 0 {
		t.Fatal("GET sent a command")
	}
}

func TestPolicyEditorRevisionFence(t *testing.T) {
	h := newEditRig(t, "1", membershipSWTPolicy, membershipSchedule)
	policyCall(t, h, "retry-valve", policyTestRetry, 202)
	historyRun(t, h.b, "UPDATE valve_schedule_pushes SET state='ACKED'",
		"CREATE TRIGGER skip_ready BEFORE UPDATE OF conditional_control_json ON valve_settings BEGIN SELECT RAISE(IGNORE); END")
	readiness := func() jsvalue.Value { return editorGET(t, h).Get("valves").List[0].Get("readiness") }
	jwrWant(t, readiness(), `"revision_changed"`, "reason")
	historyRun(t, h.b, "DROP TRIGGER skip_ready", "CREATE TRIGGER fail_ready BEFORE UPDATE OF conditional_control_json ON valve_settings BEGIN SELECT RAISE(ABORT,'blocked'); END")
	membershipExpect(t, membershipCall(h.b, "GET", editorPath, h.token, ""), 500, "")
	membershipRead(t, h.b, "SELECT json_extract(conditional_control_json,'$.readiness.state') FROM valve_settings", "PENDING")
	historyRun(t, h.b, "DROP TRIGGER fail_ready", "UPDATE valve_settings SET strega_generation='GEN2'")
	jwrWant(t, readiness(), `"generation_mismatch"`, "reason")
	historyRun(t, h.b, "UPDATE valve_settings SET strega_generation='GEN1'", "DELETE FROM valve_schedule_pushes")
	jwrWant(t, readiness(), `"invalid_required_push_set"`, "reason")
}
