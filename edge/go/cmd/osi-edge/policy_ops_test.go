package main

import (
	"encoding/base64"
	"errors"
	"strings"
	"testing"

	"osi-edge/internal/jsvalue"
)

const policyTestPath = "/api/irrigation-zones/11/irrigation-policy/"
const policyTestRetry = `{"device_eui":"a840410000000001"}`
const policyTestNorth = "11111111-1111-4111-8111-111111111111"

func policyCall(t *testing.T, h *editRig, route, body string, status int) jsvalue.Value {
	t.Helper()
	method := "POST"
	if strings.HasPrefix(route, "decisions") {
		method = "GET"
	}
	w := membershipCall(h.b, method, policyTestPath+route, h.token, body)
	membershipExpect(t, w, status, "")
	v, err := jsvalue.Parse(w.Body.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestPolicyOpsGuards(t *testing.T) {
	for _, scoped := range []string{"", "1"} {
		h := newEditRig(t, scoped, membershipSWTPolicy, membershipSchedule)
		token := h.token
		before := membershipUnchanged(t, h.b)
		for _, route := range []string{"pause", "retry-valve", "decisions"} {
			h.token = ""
			policyCall(t, h, route, "", 401)
			h.token = historySessionToken(t, 2, "other")
			status := 403
			if scoped == "1" {
				status = 404
			}
			policyCall(t, h, route, policyTestRetry, status)
			h.token = historySessionToken(t, 3, "viewer")
			status = 403
			if route == "decisions" && scoped == "1" {
				status = 200
			}
			policyCall(t, h, route, policyTestRetry, status)
			h.token = token
			method := "POST"
			if route == "decisions" {
				method = "GET"
			}
			// The stock routes are served without a recorder, and the same
			// guards answer before any transport.
			recorder := h.b.recordValve
			h.b.recordValve = nil
			membershipExpect(t, membershipCall(h.b, method, policyTestPath+route, historySessionToken(t, 3, "viewer"), policyTestRetry), status, "")
			if w := membershipCall(h.b, "OPTIONS", policyTestPath+route, token, ""); w.Code != 200 || !strings.Contains(w.Header().Get("Allow"), method) {
				t.Fatalf("OPTIONS %s = %d %q", route, w.Code, w.Header().Get("Allow"))
			}
			// Express lists the methods in registration order: flows.json
			// registers GET (node 740) before PUT (741).
			if w := membershipCall(h.b, "OPTIONS", strings.TrimSuffix(policyTestPath, "/"), token, ""); w.Code != 200 ||
				w.Header().Get("Allow") != "GET,HEAD,PUT" || w.Body.String() != "GET,HEAD,PUT" {
				t.Fatalf("OPTIONS policy = %d %q %q", w.Code, w.Header().Get("Allow"), w.Body.String())
			}
			h.b.recordValve = recorder
		}
		if len(h.log) != 0 || before != membershipUnchanged(t, h.b) {
			t.Fatal("guard changed state")
		}
	}
}

func TestPolicyOpsDecisions(t *testing.T) {
	h := newEditRig(t, "1", membershipSWTPolicy, membershipSchedule, membershipOccurrence,
		`UPDATE irrigation_occurrences SET decision_evidence_json='{"reading":30}'`,
		`INSERT INTO irrigation_occurrences(schedule_uuid,local_date,local_time,policy_uuid,device_eui,due_at)
 SELECT 'conditional',local_date,'07:00',policy_uuid,device_eui,due_at FROM irrigation_occurrences`,
		`INSERT INTO irrigation_occurrences(schedule_uuid,local_date,local_time,policy_uuid,device_eui,due_at)
 SELECT 'beta',local_date,'05:00',policy_uuid,device_eui,due_at FROM irrigation_occurrences LIMIT 1`,
		`INSERT INTO irrigation_occurrences(schedule_uuid,local_date,local_time,policy_uuid,device_eui,due_at,decision_at)
 SELECT 'last',local_date,'01:00',policy_uuid,device_eui,due_at,'2026-01-01 06:00:00' FROM irrigation_occurrences LIMIT 1`)
	before := membershipUnchanged(t, h.b)
	route := "decisions?limit=1"
	for i, want := range []string{"05:00", "06:00", "07:00", "01:00"} {
		v := policyCall(t, h, route, "", 200)
		rows := v.Get("decisions").List
		if len(rows) != 1 || rows[0].Get("local_time").MustString() != want {
			t.Fatal("cursor order", i)
		}
		cursor := v.Get("next_cursor")
		if i == 1 {
			jwrWant(t, rows[0], "30", "decision_evidence", "reading")
			raw := `{"v":1,"order_at":"2026-01-02T06:00:00.000Z","schedule_uuid":"conditional","local_date":"2026-01-02","local_time":"06:00"}`
			if cursor.MustString() != base64.RawURLEncoding.EncodeToString([]byte(raw)) {
				t.Fatal("cursor wire format")
			}
		}
		if i == 3 {
			jwrWant(t, v, "null", "next_cursor")
		} else if cursor.Kind != jsvalue.String {
			t.Fatal("missing cursor")
		}
		route = "decisions?limit=1&before=" + cursor.MustString()
	}
	if membershipUnchanged(t, h.b) != before {
		t.Fatal("decision read wrote state")
	}
	membershipRead(t, h.b, "SELECT count(*) FROM irrigation_occurrences WHERE state='PENDING'", "4")
	w := membershipCall(h.b, "GET", strings.Replace(policyTestPath, "/11/", "/"+policyTestNorth+"/", 1)+"decisions", h.token, "")
	membershipExpect(t, w, 200, "")
}

func TestPolicyOpsValidation(t *testing.T) {
	h := newEditRig(t, "")
	jwrWant(t, policyCall(t, h, "decisions", "", 200), "0", "limit")
	for _, q := range []string{"limit=0", "limit=101", "limit=1.5", "limit=bad", "before=AA==", "before=abc!", "before=" + strings.Repeat("A", 2049)} {
		policyCall(t, h, "decisions?"+q, "", 422)
	}
	for _, raw := range []string{`{"v":2}`, `{"v":1,"order_at":"2026-02-30T00:00:00Z","schedule_uuid":"s","local_date":"d","local_time":"t"}`, `{"v":1,"order_at":"2026-01-01T00:00:00Z"}`} {
		policyCall(t, h, "decisions?before="+base64.RawURLEncoding.EncodeToString([]byte(raw)), "", 422)
	}
	policyCall(t, h, "pause", "{}", 404)
	policyCall(t, h, "pause", `{"policy":{"zone_id":12}}`, 409)
	policyCall(t, h, "pause", `{"extra":"`+strings.Repeat("a", 262144)+`"}`, 413)
	policyCall(t, h, "retry-valve", policyTestRetry, 409)
	policyCall(t, h, "retry-valve", `{"deveui":"bad"}`, 422)
	policyCall(t, h, "retry-valve", `{"deveui":"A840410000000001","generation":"GEN1"}`, 400)
	policyCall(t, h, "retry-valve", `{"deveui":"A840410000000002"}`, 422)
	h.b.historyExec(t, membershipSWTPolicy)
	jwrWant(t, policyCall(t, h, "retry-valve", policyTestRetry, 409), `"valve_not_conditional"`, "error")
	h.b.historyExec(t, membershipOccurrence)
	h.b.historyExec(t, "UPDATE irrigation_occurrences SET decision_evidence_json='[]'")
	jwrWant(t, policyCall(t, h, "decisions", "", 422), `"decision_evidence_json"`, "reason")
}

func TestPolicyOpsPause(t *testing.T) {
	h := newEditRig(t, "1", membershipSWTPolicy, membershipSchedule, membershipOccurrence, disableSchedules, disableGrant)
	h.token = historySessionToken(t, 2, "other")
	historyRun(t, h.b,
		`INSERT INTO installation_identity(singleton_id,installation_uuid,current_gateway_device_eui,created_at,updated_at) VALUES(1,'`+grantAdmin+`','`+membershipGateway+`','a','a')`,
		`UPDATE sync_link_state SET server_url='https://cloud.invalid',cloud_user_id='42',installation_uuid='`+grantAdmin+`',peer_capabilities_request_id='test',peer_capabilities_json='["conditional_irrigation_v1"]'`,
		`UPDATE sync_link_state SET peer_capabilities_context_json=json_object('server_url',server_url,'cloud_user_id',cloud_user_id,'gateway_device_eui',gateway_device_eui,'installation_uuid',installation_uuid)`)
	v := policyCall(t, h, "pause", `{"expected_policy_version":2}`, 409)
	jwrWant(t, v, "1", "details", "actual")
	v = policyCall(t, h, "pause", `{"expected_policy_version":1,"zoneRef":11}`, 200)
	jwrWant(t, v, "false", "policy", "enabled")
	jwrWant(t, v, "2", "policy", "sync_version")
	jwrWant(t, v, `"SWT"`, "policy", "condition", "kind")
	jwrWant(t, v, "[]", "active_expectations")
	membershipRead(t, h.b, disableState, "0:1,1:1,1:1")
	membershipRead(t, h.b, "SELECT state FROM irrigation_occurrences", "PENDING")
	membershipRead(t, h.b, `SELECT count(*) FROM sync_outbox WHERE op='IRRIGATION_POLICY_UPSERTED' AND sync_version=2 AND json_extract(payload_json,'$.enabled')=0`, "1")
	membershipRead(t, h.b, `SELECT count(*) FROM sync_outbox WHERE op='SCHEDULE_UPSERTED' AND sync_version=1 AND json_extract(payload_json,'$.enabled')=0`, "1")
	jwrWant(t, policyCall(t, h, "pause", "{}", 200), "3", "policy", "sync_version")
}

func TestPolicyOpsCancellation(t *testing.T) {
	h := newEditRig(t, "", membershipSWTPolicy, membershipSchedule, editPending,
		"UPDATE valve_actuation_expectations SET trigger='conditional'",
		strings.NewReplacer("'pending'", "'manual'", "'open-1'", "'open-2'").Replace(editPending))
	var calls []policyIntent
	h.b.recordPolicy = func(in policyIntent) jsvalue.Value {
		if writerTail(&h.b.valves, membershipValve) != nil {
			t.Fatal("pause held writer after commit")
		}
		membershipRead(t, h.b, "SELECT enabled FROM irrigation_policies", "0")
		calls = append(calls, in)
		return jsvalue.Obj(jsvalue.Property("pending", jsvalue.Bool(true)))
	}
	v := policyCall(t, h, "pause", "{}", 202)
	if len(calls) != 2 || !calls[0].wholeQueue || calls[0].expectationID != "pending" || calls[0].reason != "conditional_policy_paused" || calls[1].zoneUUID != policyTestNorth || len(calls[1].valveEUIs) != 1 || calls[1].valveEUIs[0] != membershipValve || len(v.Get("cancellations").List) != 1 || len(h.log) != 0 {
		t.Fatal("unexpected cancellation or notification", calls)
	}
	// Without a recorder the 0.9 route still passes a transport, one that
	// fails every call when ChirpStack is not configured: the open that was
	// never sent is cancelled locally, the ordinary open is left alone.
	h.b.recordPolicy = nil
	v = policyCall(t, h, "pause", "{}", 200)
	if c := v.Get("cancellations").List; len(c) != 1 || !c[0].Get("ok").Bool || c[0].Get("expectationId").MustString() != "pending" {
		t.Fatal(valveJSON(v))
	}
	membershipRead(t, h.b, "SELECT sync_version FROM irrigation_policies", "3")
	membershipRead(t, h.b, "SELECT group_concat(expectation_id||':'||reconciliation_state) FROM (SELECT * FROM valve_actuation_expectations ORDER BY expectation_id)", "manual:PENDING_OBSERVATION,pending:CANCELLED")
}

func TestPolicyOpsRetry(t *testing.T) {
	for _, generation := range []string{"GEN1", "GEN2"} {
		h := newEditRig(t, "1", membershipSWTPolicy, membershipSchedule, disableGrant)
		h.token = historySessionToken(t, 2, "other")
		h.b.historyExec(t, "INSERT INTO valve_settings(device_eui,strega_generation) VALUES('"+membershipValve+"','"+generation+"')")
		count := 7
		if generation == "GEN2" {
			count = 1
		}
		notifications := 0
		h.b.recordPolicy = func(in policyIntent) jsvalue.Value {
			if in.zoneUUID != policyTestNorth || len(in.valveEUIs) != 1 || in.valveEUIs[0] != membershipValve || writerTail(&h.b.valves, membershipValve) != nil {
				t.Fatal("wrong projection keys or writer held")
			}
			notifications++
			return jsvalue.Nil()
		}
		var previous jsvalue.Value
		for i := 0; i < 2; i++ {
			v := policyCall(t, h, "retry-valve", policyTestRetry, 202)
			h.expect(t, "clear", count)
			jwrWant(t, v, "null", "send")
			jwrWant(t, v, "true", "force")
			jwrWant(t, v, `"CONDITIONAL"`, "mode")
			ids := v.Get("required_push_ids")
			rows := v.Get("rows").List
			if len(ids.List) != count || len(rows) != count || v.Get("generation").MustString() != generation {
				t.Fatal("clear revision")
			}
			for j, row := range rows {
				if row.Get("push_id").MustString() != ids.List[j].MustString() {
					t.Fatal("push identity")
				}
				data, port := strings.Repeat("FF", 24), 14+j
				if count == 1 {
					data, port = "80", 25
				}
				if row.Get("payload_hex").MustString() != data || int(row.Get("fport").Num) != port || int(h.frames[j].port) != port {
					t.Fatal("clear frame", j)
				}
			}
			membershipRead(t, h.b, "SELECT json_extract(conditional_control_json,'$.desired_revision') FROM valve_settings", v.Get("revision").MustString())
			membershipRead(t, h.b, "SELECT json_extract(conditional_control_json,'$.readiness.state') FROM valve_settings", "PENDING")
			if i == 1 {
				jwrWant(t, v, jwrJSON(t, previous, "required_push_ids"), "predecessor_push_ids")
				if previous.Get("revision").MustString() == v.Get("revision").MustString() {
					t.Fatal("retry reused revision")
				}
			}
			previous = v
		}
		if notifications != 2 {
			t.Fatal("notification count", notifications)
		}
		membershipRead(t, h.b, "SELECT count(*)=2*sum(state='QUEUED') AND sum(state='QUEUED')=sum(state='SUPERSEDED') FROM valve_schedule_pushes", "1")
	}
}

func TestPolicyOpsRollback(t *testing.T) {
	for _, route := range []string{"pause", "retry-valve"} {
		h := newEditRig(t, "1", membershipSWTPolicy, membershipSchedule, disableSchedules)
		table := "sync_outbox"
		if route == "retry-valve" {
			table = "valve_settings"
		}
		h.b.historyExec(t, "CREATE TRIGGER fail_policy BEFORE INSERT ON "+table+" BEGIN SELECT RAISE(ABORT,'forced'); END")
		h.b.recordPolicy = func(policyIntent) jsvalue.Value { t.Fatal("notification after rollback"); return jsvalue.Nil() }
		before := membershipUnchanged(t, h.b)
		policyCall(t, h, route, policyTestRetry, 500)
		membershipRead(t, h.b, disableState, "1:1,1:1,1:1")
		if membershipUnchanged(t, h.b) != before || writerTail(&h.b.valves, membershipValve) != nil {
			t.Fatal("leaked writer or change")
		}
		h.b.historyExec(t, "UPDATE sync_link_state SET link_attempt_json='{}'")
		jwrWant(t, policyCall(t, h, route, policyTestRetry, 409), `"link_in_progress"`, "reason")
		h.expect(t, "", 0)
	}
}

func TestPolicyOpsWriterRecheck(t *testing.T) {
	h := newEditRig(t, "1", membershipSWTPolicy, membershipSchedule, disableGrant)
	a := policyAccess{actor: zoneActor{id: 2, uuid: storedOf("other-account"), role: storedOf("researcher")}, scoped: true, id: 11, uuid: storedOf(policyTestNorth)}
	ctx := t.Context()
	if err := a.authorize(ctx, h.b.db, true); err != nil {
		t.Fatal(err)
	}
	h.b.historyExec(t, "UPDATE user_zone_assignments SET deleted_at='2026-01-01' WHERE user_uuid='other-account'")
	h.b.writes.RLock()
	defer h.b.writes.RUnlock()
	before := membershipUnchanged(t, h.b)
	_, pauseErr := h.b.pausePolicy(ctx, a, jsvalue.Value{})
	_, retryErr := h.b.retryPolicyValve(ctx, a, membershipValve)
	for _, err := range []error{pauseErr, retryErr} {
		var refusal *scheduleError
		if !errors.As(err, &refusal) || refusal.status != 404 {
			t.Fatal("revocation missed", err)
		}
	}
	if membershipUnchanged(t, h.b) != before || writerTail(&h.b.valves, membershipValve) != nil {
		t.Fatal("scope loss leaked state")
	}
	h.expect(t, "", 0)
}

func TestPolicyOpsMixedMode(t *testing.T) {
	h := newEditRig(t, "", membershipSWTPolicy, membershipSchedule, editWeekly)
	jwrWant(t, policyCall(t, h, "retry-valve", policyTestRetry, 409), `"mixed_schedule_mode"`, "reason")
	membershipRead(t, h.b, "SELECT COUNT(*) FROM valve_schedule_pushes", "0")
	h.expect(t, "", 0)
}
