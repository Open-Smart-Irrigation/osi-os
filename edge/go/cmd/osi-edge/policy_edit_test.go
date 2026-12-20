package main

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"osi-edge/internal/jsvalue"
)

const editCondition = `{"kind":"DENDRO","minimum_stress":"mild","response_mode":"fixed"}`
const editTarget = `{"device_eui":"a840410000000001","expected_sync_version":null,"weekdays_mask":1,"start_time":"06:00","duration_minutes":20,"execution":"conditional"}`
const editCreate = `{"expected_policy_version":null,"timezone":"UTC","condition":` + editCondition + `,"schedules":[` + editTarget + `]}`

var editDisabled = `{"enabled":false,` + editCreate[1:]

func editQualified(jsvalue.Value) jsvalue.Value {
	v, _ := jsvalue.Parse([]byte(`{"qualified":true,"identity":"synthetic","margin_seconds":1}`))
	return v
}

func editPolicyRig(t *testing.T, scoped string, sql ...string) *editRig {
	t.Helper()
	h := newEditRig(t, scoped, sql...)
	editPolicyLink(t, h.b)
	return h
}

// editPolicyLink links the gateway with the conditional irrigation peer
// capability the policy writes require.
func editPolicyLink(t *testing.T, b *backend) {
	t.Helper()
	historyRun(t, b,
		`INSERT INTO installation_identity(singleton_id,installation_uuid,current_gateway_device_eui,created_at,updated_at) VALUES(1,'`+grantAdmin+`','`+membershipGateway+`','a','a')`,
		`UPDATE sync_link_state SET server_url='https://cloud.invalid',cloud_user_id='42',installation_uuid='`+grantAdmin+`',peer_capabilities_request_id='test',peer_capabilities_json='["conditional_irrigation_v1"]'`,
		`UPDATE sync_link_state SET peer_capabilities_context_json=json_object('server_url',server_url,'cloud_user_id',cloud_user_id,'gateway_device_eui',gateway_device_eui,'installation_uuid',installation_uuid)`)
}

func editPUT(t *testing.T, h *editRig, body string, status int, code string) jsvalue.Value {
	t.Helper()
	w := membershipCall(h.b, "PUT", editorPath, h.token, body)
	membershipExpect(t, w, status, "")
	v, err := jsvalue.Parse(w.Body.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if code != "" {
		jwrWant(t, v, `"`+code+`"`, "error")
	}
	return v
}

func TestPolicyEditGuards(t *testing.T) {
	for _, scoped := range []string{"", "1"} {
		h := editPolicyRig(t, scoped)
		orig := h.token
		h.token = ""
		editPUT(t, h, editCreate, 401, "")
		h.token = historySessionToken(t, 3, "viewer")
		editPUT(t, h, editCreate, 403, "")
		h.token = historySessionToken(t, 2, "other")
		status := 403
		if scoped == "1" {
			status = 404
		}
		editPUT(t, h, editCreate, status, "")
		h.token = orig
		editPUT(t, h, `{"zone_id":12}`, 409, "zone_identity_conflict")
		editPUT(t, h, editCreate, 503, "qualification_unavailable")
		h.b.historyExec(t, "UPDATE sync_link_state SET peer_capabilities_context_json='{}'")
		editPUT(t, h, editCreate, 503, "conditional_irrigation_unsupported")
		// Without a recorder the stock route answers the same refusal, and
		// reads stay served.
		h.b.recordValve = nil
		editPUT(t, h, editCreate, 503, "conditional_irrigation_unsupported")
		for method, status := range map[string]int{"HEAD": 405, "GET": 200, "OPTIONS": 200} {
			membershipExpect(t, membershipCall(h.b, method, editorPath, orig, ""), status, "")
		}
		membershipRead(t, h.b, "SELECT count(*) FROM irrigation_policies", "0")
		h.expect(t, "", 0)
	}
}

func TestPolicyEditLifecycle(t *testing.T) {
	h := editPolicyRig(t, "1", disableGrant, disableSchedules)
	h.token = historySessionToken(t, 2, "other")
	notifications := 0
	h.b.recordPolicy = func(in policyIntent) jsvalue.Value {
		if writerTail(&h.b.valves, membershipValve) != nil || in.zoneUUID != policyTestNorth {
			t.Fatal("notification before writer release or wrong zone")
		}
		if notifications == 0 {
			membershipRead(t, h.b, "SELECT count(*) FROM irrigation_policies", "1")
			if len(in.valveEUIs) != 2 || in.valveEUIs[0] != membershipValve || in.valveEUIs[1] != membershipValve {
				t.Fatal("revision and schedule keys", in.valveEUIs)
			}
		}
		notifications++
		return jsvalue.Nil()
	}
	created := editPUT(t, h, editDisabled, 202, "")
	h.expect(t, "clear", 7)
	jwrWant(t, created, "false", "policy", "enabled")
	jwrWant(t, created, "null", "activation_from")
	jwrWant(t, created, "[]", "revision_results")
	jwrWant(t, created, `"CONDITIONAL"`, "mode")
	jwrWant(t, created, "10", "policy", "delivery_settings", membershipValve, "delivery_interval_minutes")
	membershipRead(t, h.b, "SELECT enabled FROM irrigation_schedules WHERE irrigation_zone_id=11", "0")
	membershipRead(t, h.b, "SELECT count(*) FROM sync_outbox WHERE op='IRRIGATION_POLICY_UPSERTED' AND sync_version=1", "1")
	membershipRead(t, h.b, "SELECT count(*) FROM sync_outbox WHERE op='VALVE_SCHEDULE_UPSERTED' AND json_extract(payload_json,'$.condition_policy_uuid') IS NOT NULL", "1")
	resume := `{"expected_policy_version":1,"enabled":true}`
	editPUT(t, h, resume, 503, "qualification_unavailable")
	h.b.policyQualification = editQualified
	enabled := editPUT(t, h, resume, 200, "")
	jwrWant(t, enabled, "2", "policy", "sync_version")
	jwrWant(t, enabled, "[]", "revisions")
	jwrWant(t, enabled.Get("schedules").List[0], jwrJSON(t, enabled, "activation_from"), "effective_from")
	view := editorGET(t, h)
	jwrWant(t, view, "true", "policy", "enabled")
	if view.Get("next_check").Kind != jsvalue.String {
		t.Fatal("missing preview")
	}
	editPUT(t, h, resume, 409, "version_conflict")
	policyCall(t, h, "retry-valve", policyTestRetry, 202)
	h.expect(t, "clear", 7)
	policyCall(t, h, "pause", `{"expected_policy_version":2}`, 200)
	jwrWant(t, editorGET(t, h), "false", "policy", "enabled")
	jwrWant(t, policyCall(t, h, "decisions", "", 200), "[]", "decisions")
	if notifications != 4 {
		t.Fatal("postcommit notifications", notifications)
	}
}

func TestPolicyEditConversion(t *testing.T) {
	h := editPolicyRig(t, "", editWeekly)
	request := func(version, execution string) string {
		sv := jwrDB(t, h.b, "SELECT sync_version FROM valve_schedules WHERE schedule_uuid='"+editID+"'")
		return fmt.Sprintf(`{"expected_policy_version":%s,"condition":%s,"enabled":false,"timezone":"UTC","schedule_edits":[{"schedule_uuid":"%s","expected_sync_version":%s,"execution":"%s"}]}`, version, editCondition, editID, sv, execution)
	}
	first := request("null", "conditional")
	v := editPUT(t, h, first, 202, "")
	h.expect(t, "clear", 7)
	if len(v.Get("revisions").List) != 1 {
		t.Fatal("missing revision")
	}
	stale := strings.Replace(first, "null", "1", 1)
	editPUT(t, h, stale, 409, "version_conflict")
	fixed := editPUT(t, h, request("1", "always"), 200, "")
	h.expect(t, "fixed_conversion", 0)
	jwrWant(t, fixed, `"FIXED"`, "mode")
	jwrWant(t, fixed, `["A840410000000001"]`, "fixed_conversions")
	jwrWant(t, fixed, "[]", "fixed_results")
	membershipRead(t, h.b, "SELECT count(*) FROM valve_schedules WHERE condition_policy_uuid IS NULL", "1")
	membershipRead(t, h.b, "SELECT count(*) FROM valve_schedule_pushes WHERE state='QUEUED'", "7")
}

func TestPolicyEditHEAD(t *testing.T) {
	h := editPolicyRig(t, "1")
	editPUT(t, h, editDisabled, 202, "")
	h.b.historyExec(t, "UPDATE valve_schedule_pushes SET state='ACKED'")
	membershipExpect(t, membershipCall(h.b, "HEAD", editorPath, h.token, ""), 405, "")
	membershipRead(t, h.b, "SELECT json_extract(conditional_control_json,'$.readiness.state') FROM valve_settings", "PENDING")
	jwrWant(t, editorGET(t, h).Get("valves").List[0], "true", "readiness", "ready")
}

func TestPolicyEditValidation(t *testing.T) {
	h := editPolicyRig(t, "")
	for _, tc := range []struct {
		replace, with, code string
		status              int
	}{
		{"expected_policy_version", "surprise", "unknown_policy_field", 400},
		{"null", "1", "expected_policy_version_required", 400},
		{"UTC", "Wrong/Zone", "invalid_timezone", 422},
		{"mild", "none", "invalid_minimum_stress", 422},
		{"06:00", "25:08", "invalid_start_time", 422},
		{"conditional", "always", "no_targets", 422},
		{"a840410000000001", "a840410000000005", "device_not_in_zone", 422},
		{"a840410000000001", "a840410000000002", "not_a_valve", 422},
		{editCondition, `{"kind":"VWC"}`, "vwc_condition_disabled", 422},
		{editCondition, `{"kind":"SWT","threshold_kpa":0}`, "invalid_threshold", 422},
		{editCondition, `{"kind":"SWT","threshold_kpa":12,"sources":[{"device_eui":"A840410000000002","channel":"swt_1"}]}`, "source_ineligible", 422},
	} {
		editPUT(t, h, strings.Replace(editCreate, tc.replace, tc.with, 1), tc.status, tc.code)
	}
	editPUT(t, h, `{}`, 422, "no_targets")
	h.b.historyExec(t, "UPDATE sync_link_state SET link_attempt_json='{}'")
	editPUT(t, h, editCreate, 409, "link_in_progress")
	membershipRead(t, h.b, "SELECT count(*) FROM valve_schedules", "0")
}

func TestPolicyEditClock(t *testing.T) {
	h := editPolicyRig(t, "", "UPDATE devices SET irrigation_zone_id=11 WHERE deveui='"+membershipFree+"'")
	h.b.policyQualification = editQualified
	body := strings.Replace(editCreate, editCondition, `{"kind":"SWT","threshold_kpa":22,"sources":[{"device_eui":"a840410000000004","channel":"SWT_WM1"}]}`, 1)
	historyRun(t, h.b, "INSERT OR REPLACE INTO irrigation_runtime_state(singleton_id,last_decided_due_at) VALUES(1,'2999-01-01 00:00:00')")
	editPUT(t, h, body, 503, "clock_untrusted")
	historyRun(t, h.b, "UPDATE irrigation_runtime_state SET last_decided_due_at=NULL",
		`WITH RECURSIVE n(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM n WHERE i<255) INSERT INTO device_data(deveui,recorded_at,swt_wm1) SELECT 'A840410000000004',datetime('2025-01-01','+'||i||' minutes'),1 FROM n`,
		`INSERT INTO device_data(deveui,recorded_at,swt_wm1) VALUES('A840410000000004','2999-01-01 01:00:00',1)`)
	editPUT(t, h, body, 503, "clock_untrusted")
	h.b.historyExec(t, "UPDATE device_data SET recorded_at='bad' WHERE recorded_at LIKE '2999%'")
	jwrWant(t, editPUT(t, h, body, 503, "clock_untrusted"), `"latestSample"`, "details", "bound")
	h.b.historyExec(t, "DELETE FROM device_data WHERE recorded_at='bad'")
	v := editPUT(t, h, body, 202, "")
	jwrWant(t, v.Get("policy").Get("condition").Get("sources").List[0], `"swt_1"`, "channel")
}

func TestPolicyEditRollback(t *testing.T) {
	h := editPolicyRig(t, "1", disableSchedules, `CREATE TRIGGER reject_clear BEFORE INSERT ON valve_schedule_pushes BEGIN SELECT RAISE(ABORT,'synthetic'); END`)
	before := membershipUnchanged(t, h.b)
	h.b.recordPolicy = func(policyIntent) jsvalue.Value { t.Fatal("notification after rollback"); return jsvalue.Nil() }
	editPUT(t, h, editDisabled, 500, "")
	if membershipUnchanged(t, h.b) != before {
		t.Fatal("partial write")
	}
	for _, table := range []string{"irrigation_policies", "valve_schedules", "valve_schedule_pushes", "valve_settings"} {
		membershipRead(t, h.b, "SELECT count(*) FROM "+table, "0")
	}
	membershipRead(t, h.b, "SELECT enabled FROM irrigation_schedules WHERE irrigation_zone_id=11", "1")
	h.expect(t, "", 0)
}

func TestPolicyEditRevocation(t *testing.T) {
	h := editPolicyRig(t, "1", disableGrant)
	a := policyAccess{actor: zoneActor{id: 2, uuid: storedOf("other-account"), role: storedOf("researcher")}, scoped: true, id: 11, uuid: storedOf(policyTestNorth)}
	ctx := t.Context()
	if err := a.authorize(ctx, h.b.db, true); err != nil {
		t.Fatal(err)
	}
	h.b.historyExec(t, "UPDATE user_zone_assignments SET deleted_at='2026-01-01' WHERE user_uuid='other-account'")
	body, _ := jsvalue.Parse([]byte(editDisabled))
	h.b.writes.RLock()
	defer h.b.writes.RUnlock()
	_, err := h.b.editPolicy(ctx, a, body)
	var refusal *scheduleError
	if !errors.As(err, &refusal) || refusal.status != 404 || writerTail(&h.b.valves, membershipValve) != nil {
		t.Fatal("revocation or writer release", err)
	}
	membershipRead(t, h.b, "SELECT count(*) FROM irrigation_policies", "0")
}

func TestPolicyEditFeasibility(t *testing.T) {
	h := editPolicyRig(t, "")
	body := strings.Replace(editDisabled, "UTC", "Europe/Zurich", 1)
	// A two-hour local gap shrinks to one on the DST transition Sunday.
	first := strings.Replace(editTarget, "06:00", "01:30", 1)
	second := strings.Replace(editTarget, "06:00", "03:30", 1)
	both := strings.Replace(body, editTarget, first+","+second, 1)
	v := editPUT(t, h, both, 422, "schedule_infeasible")
	jwrWant(t, v.Get("details").Get("reasons").List[0], `"minimum_gap"`, "code")
	budget := strings.Replace(body, `"enabled":false`, `"enabled":false,"max_daily_minutes":19`, 1)
	v = editPUT(t, h, budget, 422, "schedule_infeasible")
	jwrWant(t, v.Get("details").Get("reasons").List[0], `"daily_budget"`, "code")
	v = editPUT(t, h, strings.Replace(body, "06:00", "02:30", 1), 202, "")
	bounds := v.Get("validation").Get("resolved_bounds").List
	if len(bounds) < 57 || len(bounds) > 60 {
		t.Fatal("weekly horizon", len(bounds))
	}
	jwrWant(t, bounds[0], "31", "delivery_allowance_minutes")
	start, ok := policyTime(bounds[0].Get("dueAt"))
	end, valid := policyTime(bounds[0].Get("future_effect_end"))
	if !ok || !valid || end.Sub(start) != 51*time.Minute {
		t.Fatal("reservation bounds")
	}
}

func TestPolicyEditVWC(t *testing.T) {
	h := editPolicyRig(t, "1",
		`UPDATE devices SET type_id='DRAGINO_SDI12',sdi12_probe_profile='GENERIC_VWC',sdi12_probe_status='manual',sdi12_value_count=2 WHERE deveui='A840410000000002'`,
		"INSERT OR REPLACE INTO app_settings(key,value) VALUES('conditional_irrigation_vwc_enabled','true')")
	h.b.policyQualification = editQualified
	body := strings.Replace(editCreate, editCondition, `{"kind":"VWC","threshold_percent":0,"sources":[{"device_eui":"A840410000000002","channel":"vwc_2"}]}`, 1)
	editPUT(t, h, strings.Replace(body, "vwc_2", "vwc_3", 1), 422, "source_ineligible")
	editPUT(t, h, body, 202, "")
	jwrWant(t, editorGET(t, h), "0", "policy", "condition", "threshold_percent")
}

func TestPolicyEditConflicts(t *testing.T) {
	h := editPolicyRig(t, "", editPending)
	editPUT(t, h, editDisabled, 409, "valve_busy")
	// Expire the ordinary reservation and drop the pending marker so only
	// the dispatch conflict check can refuse these owners.
	h.b.historyExec(t, `UPDATE valve_actuation_expectations SET reconciliation_state='UNKNOWN',expected_close_at='2001-01-01T00:00:00Z'`)
	const flushed = `"phase":"UNKNOWN","first_invalidated_by_flush":true,"invalidated_by_flush":true`
	for _, state := range []string{"{" + flushed + "}", "{" + flushed + `,"effect_snapshot":{}}`} {
		h.b.historyExec(t, "UPDATE valve_actuation_expectations SET transport_json='"+state+"'")
		editPUT(t, h, editDisabled, 409, "valve_busy")
	}
	h.b.historyExec(t, "UPDATE valve_actuation_expectations SET command_id=NULL")
	const expired = `{"physical_run":{"version":1,"source":"explicit_report","earliest_possible_start_at":null,"latest_possible_end_at":"2001-01-01T00:00:00Z"}}`
	for _, state := range []string{"{", strings.Replace(expired, "version", "missing", 1),
		strings.Replace(expired, "explicit_report", "unknown", 1),
		strings.Replace(expired, "earliest_possible_start_at", "missing", 1),
		strings.Replace(expired, "null", `"invalid"`, 1)} {
		h.b.historyExec(t, "UPDATE valve_actuation_expectations SET transport_json='"+state+"'")
		editPUT(t, h, editDisabled, 409, "valve_busy")
	}
	h.b.historyExec(t, "UPDATE valve_actuation_expectations SET transport_json='"+expired+"'")
	h.b.historyExec(t, `INSERT INTO valve_settings(device_eui) VALUES('`+membershipValve+`')`)
	for _, owner := range []string{flushed + `,"fPort":2`, `"effect_snapshot":{},"fPort":28`,
		`"phase":"ACCEPTED","fPort":null,"fport":null`, `"phase":"INTENT","fport":"Infinity"`,
		`"phase":"ATTEMPTED","fPort":27,"data":"MQ=="`} {
		h.b.historyExec(t, `UPDATE valve_settings SET conditional_control_json='{"opaque":[{`+owner+`}]}'`)
		editPUT(t, h, editDisabled, 409, "valve_busy")
	}
	// A valid expired report and a known non-actuating port let validation proceed.
	h.b.historyExec(t, `UPDATE valve_settings SET conditional_control_json='{"opaque":[{"phase":"UNKNOWN","fPort":0}]}'`)
	editPUT(t, h, editCreate, 503, "qualification_unavailable")
	h.b.historyExec(t, editWeekly)
	editPUT(t, h, editDisabled, 409, "mixed_schedule_mode")
	membershipRead(t, h.b, "SELECT count(*) FROM irrigation_policies", "0")
	h.expect(t, "", 0)
}

func TestPolicyEditConcurrent(t *testing.T) {
	h := editPolicyRig(t, "1", editWeekly,
		"UPDATE devices SET type_id='STREGA_VALVE',irrigation_zone_id=11 WHERE deveui='"+membershipFree+"'",
		strings.NewReplacer(membershipValve, membershipFree, editID, "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa").Replace(editWeekly))
	h.b.recordValve = func(string, string, []planPush) error { return nil }
	rows := editorGET(t, h).Get("schedules").List
	if len(rows) != 2 {
		t.Fatal("writer fixture")
	}
	input := func(i int) string {
		r := rows[i]
		return fmt.Sprintf(`{"schedule_uuid":"%s","expected_sync_version":%s,"device_eui":"%s","execution":"conditional"}`, r.Get("schedule_uuid").MustString(), r.Get("sync_version").MustString(), r.Get("device_eui").MustString())
	}
	requests := []string{strings.Replace(editDisabled, editTarget, input(0)+","+input(1), 1), strings.Replace(editDisabled, editTarget, input(1)+","+input(0), 1)}
	start := make(chan struct{})
	replies := make(chan int, 2)
	for _, request := range requests {
		go func(body string) { <-start; replies <- membershipCall(h.b, "PUT", editorPath, h.token, body).Code }(request)
	}
	close(start)
	a, b := <-replies, <-replies
	// Both supplied a null create version. Once the first commits the other
	// must supply an integer expected_policy_version.
	if !(a == 202 && b == 400 || a == 400 && b == 202) {
		t.Fatal("concurrent responses", a, b)
	}
	membershipRead(t, h.b, "SELECT count(*) FROM valve_schedules WHERE condition_policy_uuid IS NOT NULL", "2")
	membershipRead(t, h.b, "SELECT count(*) FROM valve_schedule_pushes", "14")
	for _, k := range []string{membershipValve, membershipFree} {
		if writerTail(&h.b.valves, k) != nil {
			t.Fatal("leaked writer")
		}
	}
}
