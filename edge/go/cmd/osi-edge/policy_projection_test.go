package main

import (
	"context"
	"osi-edge/internal/jsvalue"
	"strings"
	"testing"
	"time"
)

const projectionTable = "conditional_irrigation_sync_projections"
const projectionEvents = "SELECT count(*) FROM sync_outbox WHERE aggregate_type IN ('IRRIGATION_POLICY_RUNTIME','IRRIGATION_POLICY_VALVE_RUNTIME','IRRIGATION_POLICY_DECISION')"
const projectionTestKey = policyTestNorth + "|conditional|2026-01-04|06:00"

func projectionFixture(t *testing.T, h *editRig) *time.Time {
	t.Helper()
	now := policyTick
	h.b.projections = &policyPublisher{now: func() time.Time { return now }, warn: func(err error) { t.Error(err) }}
	return &now
}
func projectionRead(t *testing.T, h *editRig, kind string) jsvalue.Value {
	t.Helper()
	raw := jwrDB(t, h.b, "SELECT payload_json FROM "+projectionTable+" WHERE projection_kind=?", kind)
	v, err := jsvalue.Parse([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	return v
}
func projectionTrusted() jsvalue.Value {
	return jsvalue.Obj(jsvalue.Property("trusted", jsvalue.Bool(true)), jsvalue.Property("reason", jsvalue.Str("trusted")))
}

func TestPolicyProjectionCanonical(t *testing.T) {
	h := editPolicyRig(t, "", membershipSWTPolicy, membershipSchedule)
	projectionFixture(t, h)
	h.b.publishPolicyKeys(context.Background(), nil)
	membershipRead(t, h.b, "SELECT payload_hash FROM "+projectionTable+" WHERE projection_kind='VALVE_RUNTIME'", "725e69c1b852b510644799db981c1333bdc8676cf815ea375d144a5e08ccfa01")
	membershipRead(t, h.b, projectionEvents, "2")
	membershipRead(t, h.b, `SELECT count(*) FROM sync_outbox e JOIN conditional_irrigation_sync_projections p ON e.aggregate_key=p.projection_key AND e.sync_version=p.projection_revision AND e.payload_json=p.payload_json WHERE length(e.event_uuid)=32 AND e.gateway_device_eui='0016C001F1000001' AND e.op IN ('IRRIGATION_POLICY_RUNTIME_CHANGED','IRRIGATION_POLICY_VALVE_RUNTIME_CHANGED')`, "2")
	v := projectionRead(t, h, "POLICY_RUNTIME")
	jwrWant(t, v, "false", "qualification", "qualified")
	jwrWant(t, v, `"clock_untrusted"`, "clock", "reason")
	jwrWant(t, v, "null", "valid_until")
	if len(v.Get("eligible_sources").List) == 0 || len(v.Get("source_choices").Get("DENDRO").List) != 1 {
		t.Fatal(valveJSON(v))
	}
}

func TestPolicyProjectionRefresh(t *testing.T) {
	h := editPolicyRig(t, "", membershipSWTPolicy, strings.Replace(membershipSchedule, "'06:00'", "'07:00'", 1))
	now := projectionFixture(t, h)
	h.b.projections.clock = projectionTrusted
	h.b.projections.qualify = editQualified
	keys := &projectionKeys{zones: []string{"", policyTestNorth, " " + policyTestNorth}, valves: []string{membershipValve, membershipValve}}
	ctx := context.Background()
	h.b.publishPolicyKeys(ctx, keys)
	v := projectionRead(t, h, "POLICY_RUNTIME")
	jwrWant(t, v, "true", "qualification", "qualified")
	jwrWant(t, v, `"2026-01-04T06:07:00.000Z"`, "valid_until")
	if strings.Contains(valveJSON(v), "synthetic") {
		t.Fatal("qualification identity leaked")
	}
	h.b.historyExec(t, "DELETE FROM sync_outbox")
	*now = policyTick.Add(5*time.Minute - time.Millisecond)
	h.b.publishPolicyKeys(ctx, keys)
	membershipRead(t, h.b, projectionEvents, "0")
	*now = now.Add(time.Millisecond)
	h.b.publishPolicyKeys(ctx, keys)
	membershipRead(t, h.b, projectionEvents, "2")
	membershipRead(t, h.b, "SELECT count(*) FROM "+projectionTable+" WHERE projection_revision=2", "2")
}

func TestPolicyProjectionPeer(t *testing.T) {
	for _, set := range []string{"linked=0", "peer_capabilities_json='[]'", "peer_capabilities_context_json='{}'", "peer_capabilities_request_id=NULL", "gateway_device_eui='0016C001F1000002'"} {
		h := editPolicyRig(t, "", membershipSWTPolicy, membershipSchedule)
		projectionFixture(t, h)
		h.b.historyExec(t, "UPDATE sync_link_state SET "+set)
		h.b.publishPolicyKeys(context.Background(), nil)
		membershipRead(t, h.b, "SELECT count(*) FROM "+projectionTable, "2")
		membershipRead(t, h.b, projectionEvents, "0")
	}
	h := editPolicyRig(t, "", membershipSWTPolicy, membershipSchedule)
	projectionFixture(t, h)
	h.b.historyExec(t, "UPDATE installation_identity SET current_gateway_device_eui='0016C001F1000002'")
	h.b.publishPolicyKeys(context.Background(), nil)
	membershipRead(t, h.b, projectionEvents, "0")
}

func TestPolicyProjectionTombstones(t *testing.T) {
	h := editPolicyRig(t, "", membershipSWTPolicy, membershipSchedule)
	now := projectionFixture(t, h)
	ctx := context.Background()
	h.b.publishPolicyKeys(ctx, nil)
	h.b.historyExec(t, "UPDATE irrigation_policies SET deleted_at='2026-01-04T06:01:00Z'")
	*now = policyTick.Add(time.Minute)
	h.b.publishPolicyKeys(ctx, nil)
	for _, kind := range []string{"POLICY_RUNTIME", "VALVE_RUNTIME"} {
		v := projectionRead(t, h, kind)
		jwrWant(t, v, `"33333333-3333-4333-8333-333333333333"`, "policy_uuid")
		jwrWant(t, v, `"2026-01-04T06:01:00.000Z"`, "deleted_at")
		jwrWant(t, v, "2", "projection_revision")
	}
	*now = now.Add(5 * time.Minute)
	h.b.publishPolicyKeys(ctx, nil)
	jwrWant(t, projectionRead(t, h, "POLICY_RUNTIME"), `"2026-01-04T06:01:00.000Z"`, "deleted_at")
	membershipRead(t, h.b, projectionEvents, "6")
}

func TestPolicyProjectionEditor(t *testing.T) {
	h := editPolicyRig(t, "1", disableGrant, disableSchedules)
	h.token = historySessionToken(t, 2, "other")
	projectionFixture(t, h)
	h.b.projections.now = func() time.Time {
		if writerTail(&h.b.valves, membershipValve) != nil {
			t.Fatal("publication holds writer")
		}
		membershipRead(t, h.b, "SELECT count(*) FROM irrigation_policies", "1")
		return policyTick
	}
	editPUT(t, h, editDisabled, 202, "")
	membershipRead(t, h.b, projectionEvents, "2")
	jwrWant(t, projectionRead(t, h, "VALVE_RUNTIME"), "false", "update", "ready")
	editorGET(t, h)
	membershipRead(t, h.b, projectionEvents, "2")
}

func TestPolicyProjectionRetry(t *testing.T) {
	h := editPolicyRig(t, "", membershipSWTPolicy, membershipSchedule)
	projectionFixture(t, h)
	policyCall(t, h, "retry-valve", policyTestRetry, 202)
	jwrWant(t, projectionRead(t, h, "VALVE_RUNTIME"), `"awaiting_clear_ack"`, "update", "reason")
	before := jwrDB(t, h.b, "SELECT conditional_control_json FROM valve_settings WHERE device_eui=?", membershipValve)
	h.b.historyExec(t, "UPDATE valve_schedule_pushes SET state='ACKED'")
	h.b.publishPolicyKeys(context.Background(), nil)
	jwrWant(t, projectionRead(t, h, "VALVE_RUNTIME"), "true", "update", "ready")
	membershipRead(t, h.b, "SELECT conditional_control_json FROM valve_settings WHERE device_eui='"+membershipValve+"'", before)
	membershipRead(t, h.b, projectionEvents, "3")
}

func TestPolicyProjectionIncident(t *testing.T) {
	h := editPolicyRig(t, "", membershipSWTPolicy, membershipSchedule)
	projectionFixture(t, h)
	h.b.historyExec(t, `INSERT INTO valve_settings(device_eui,conditional_control_json) VALUES('A840410000000001','{"incident":{"incident_id":"i","physical_run_reference":"run","ended":false,"state":"OPEN","retry_revision":"2","private":"omit"},"generation":"GEN2","desired_revision":"r","required_push_ids":["missing"]}')`)
	h.b.publishPolicyKeys(context.Background(), nil)
	v := projectionRead(t, h, "VALVE_RUNTIME")
	jwrWant(t, v, `"generation_mismatch"`, "update", "reason")
	jwrWant(t, v, "true", "incident", "retry_pending")
	if strings.Contains(valveJSON(v), "omit") {
		t.Fatal("raw incident")
	}
}

func TestPolicyProjectionRollback(t *testing.T) {
	h := editPolicyRig(t, "", membershipSWTPolicy, membershipSchedule)
	projectionFixture(t, h)
	warnings := 0
	h.b.projections.warn = func(error) { warnings++ }
	h.b.historyExec(t, `CREATE TRIGGER fail_projection BEFORE INSERT ON sync_outbox WHEN NEW.aggregate_type='IRRIGATION_POLICY_RUNTIME' BEGIN SELECT RAISE(ABORT,'fixture'); END`)
	policyCall(t, h, "pause", `{"expected_policy_version":1}`, 200)
	if warnings != 1 {
		t.Fatal(warnings)
	}
	membershipRead(t, h.b, "SELECT enabled FROM irrigation_policies", "0")
	membershipRead(t, h.b, "SELECT count(*) FROM "+projectionTable, "0")
	membershipRead(t, h.b, projectionEvents, "0")
	h.b.historyExec(t, "DROP TRIGGER fail_projection")
	h.b.publishPolicyKeys(context.Background(), nil)
	membershipRead(t, h.b, projectionEvents, "2")
}

func TestPolicyProjectionStock(t *testing.T) {
	h := policyDueRig(t, true, policySample)
	now := projectionFixture(t, h)
	policyTickCheck(t, h, policyTick, 1)
	d := projectionRead(t, h, "DECISION")
	jwrWant(t, d, `"`+projectionTestKey+`"`, "decision_key")
	jwrWant(t, d, `"qualification_unavailable"`, "decision_reason")
	jwrWant(t, d, "40", "evidence", "evaluation", "value")
	jwrWant(t, projectionRead(t, h, "POLICY_RUNTIME"), `"`+projectionTestKey+`"`, "last_result", "decision_key")
	*now = now.Add(6 * time.Minute)
	h.b.publishPolicyKeys(context.Background(), nil)
	jwrWant(t, projectionRead(t, h, "DECISION"), "1", "projection_revision")
	h.b.historyExec(t, "DELETE FROM irrigation_occurrences")
	h.b.publishPolicyKeys(context.Background(), nil)
	d = projectionRead(t, h, "DECISION")
	jwrWant(t, d, "2", "projection_revision")
	jwrWant(t, d, `"SKIPPED"`, "state")
	jwrWant(t, d, `"2026-01-04T06:06:00.000Z"`, "deleted_at")
}

func TestPolicyProjectionQualified(t *testing.T) {
	h := policyDueRig(t, true, policySample)
	projectionFixture(t, h)
	rec := qualifiedRecorder(t)
	rec.record = func(string, jsvalue.Value) (string, error) { return "private_receipt", nil }
	if s := qualifiedTick(t, h, rec); s.dispatched != 1 {
		t.Fatal(s)
	}
	d := projectionRead(t, h, "DECISION")
	jwrWant(t, d, `"SENT"`, "state")
	jwrWant(t, d, "true", "evidence", "qualification", "qualified")
	for _, raw := range []string{"private_receipt", "effect_snapshot", "synthetic", "command_id", "bytes_hex", `"samples"`} {
		if strings.Contains(valveJSON(d), raw) {
			t.Fatal(raw)
		}
	}
	body := jsvalue.Obj()
	if err := bootstrapPolicies(context.Background(), h.b.db, &body); err != nil {
		t.Fatal(err)
	}
	jwrWant(t, body.Get("irrigation_policy_decisions").List[0], `"SENT"`, "state")
	membershipRead(t, h.b, projectionEvents, "0")
}

func TestPolicyProjectionEvidence(t *testing.T) {
	v := projectionEvidence(jsvalue.Str(`{"condition":{"kind":"vwc","threshold_percent":0},"evaluation":{"sources":[{},{"device_eui":"a840410000000001","channel":"vwc_1","samples":[{"at":"bad"},{"at":"2026-01-04T07:00:00+01:00"}]}]}}`))
	rows := v.Get("evaluation").Get("sources").List
	if len(rows) != 1 {
		t.Fatal(valveJSON(v))
	}
	jwrWant(t, rows[0], "1", "sample_count")
	jwrWant(t, rows[0], `"2026-01-04T06:00:00.000Z"`, "first_sample_at")
	jwrWant(t, v, "0", "condition", "threshold_percent")
	v = projectionEvidence(jsvalue.Str(`{"condition":{"kind":"DENDRO"},"evaluation":{"value":"high","sources":[{"analysis":{"stress":"high","action":"maintain","private":"omit","usable_tree_count":3}}]}}`))
	jwrWant(t, v, "null", "evaluation", "value")
	jwrWant(t, v.Get("evaluation").Get("sources").List[0], `"high"`, "stress")
	if strings.Contains(valveJSON(v), "omit") {
		t.Fatal("raw analysis")
	}
}

func TestPolicyProjectionKeys(t *testing.T) {
	h := editPolicyRig(t, "")
	projectionFixture(t, h)
	ctx := context.Background()
	if err := h.b.projections.publish(ctx, h.b.db, &projectionKeys{decisions: []string{"a||b|c"}}); err == nil {
		t.Fatal("invalid decision key")
	}
	h.b.publishPolicyKeys(ctx, &projectionKeys{decisions: []string{projectionTestKey, projectionTestKey}})
	d := projectionRead(t, h, "DECISION")
	jwrWant(t, d, `"DELETED"`, "decision")
	jwrWant(t, d, `"source_deleted"`, "evidence", "reason")
	membershipRead(t, h.b, projectionEvents, "1")
	// Only the bound publisher gates publication, recorder or not.
	h.b.projections = nil
	h.b.publishPolicyKeys(ctx, &projectionKeys{zones: []string{policyTestNorth}})
	membershipRead(t, h.b, projectionEvents, "1")
}
