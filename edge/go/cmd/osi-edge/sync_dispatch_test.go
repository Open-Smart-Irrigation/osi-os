package main

import (
	"fmt"
	"net/http"
	"os"
	"osi-edge/internal/jsvalue"
	"path/filepath"
	"strings"
	"testing"
)

const dispatchTrace = "77777777-8888-4999-aaaa-111111111111"
const dispatchGrant = "abababab-1111-4222-8333-444444444444"
const dispatchDevice = "A840410000000001"
const dispatchDate = "2026-01-01T12:00:00.000Z"

func dispatchMsg(id int, kind, fields string) string {
	return fmt.Sprintf(`{"commandId":%d,"commandType":%q,"payload":{"command_id":%q,"command_type":%q,%s}}`, id, kind, dispatchTrace, kind, fields)
}
func dispatchName(id int, device bool, actor, name string) string {
	kind, target := "UPSERT_ZONE_NAME", `"zone_uuid":"`+jwrZoneA+`"`
	if device {
		kind, target = "UPSERT_DEVICE_NAME", `"device_eui":"`+dispatchDevice+`"`
	}
	return dispatchMsg(id, kind, fmt.Sprintf(`%s,"actor_user_uuid":%q,"gateway_device_eui":%q,"requested_at":%q,"values":{"name":%q}`, target, actor, jwrTestGateway, dispatchDate, name))
}
func dispatchAssignment(id int, kind string, remove bool) string {
	upper := strings.ToUpper(kind)
	target := jwrZoneA
	if kind == "plot" {
		target = jwrPlotA
	}
	if remove {
		return dispatchMsg(id, "DELETE_USER_"+upper+"_ASSIGNMENT", fmt.Sprintf(`"assignment_uuid":%q,"base_sync_version":1,"effect_key":"scoped_%s_assignment:%s:1"`, dispatchGrant, kind, dispatchGrant))
	}
	return dispatchMsg(id, "UPSERT_USER_"+upper+"_ASSIGNMENT", fmt.Sprintf(`"effect_key":"scoped_%s_assignment:%s:0","%s_assignment":{"gateway_device_eui":%q,"assignment_uuid":%q,"user_uuid":%q,"%s_uuid":%q,"assigned_by_user_uuid":%q,"base_sync_version":0}`, kind, dispatchGrant, kind, jwrTestGateway, dispatchGrant, grantUser, kind, target, grantAdmin))
}
func (h *cycleRig) dispatch(msgs ...string) {
	h.t.Helper()
	poll := h.poll(cycleAnswer(200, "["+strings.Join(msgs, ",")+"]"))
	if err := h.b.dispatchCommands(h.t.Context(), poll, h.commandClock); err != nil {
		h.t.Fatal(err)
	}
}
func (h *cycleRig) ackField(id int, field, want string) {
	h.t.Helper()
	if got := jwrDB(h.t, h.b, "SELECT json_extract(payload_json,?) FROM command_ack_outbox WHERE command_id=? AND delivered_at IS NULL", "$."+field, fmt.Sprint(id)); got != want {
		h.t.Fatalf("command %d field %s = %q want %q", id, field, got, want)
	}
}

func TestSyncDispatchRoundtrip(t *testing.T) {
	h := refreshRig(t)
	h.b.historyExec(t, "DELETE FROM sync_outbox")
	msg := dispatchName(1, false, grantAdmin, "  East  ")
	h.dispatch(msg)
	h.check("SELECT name FROM irrigation_zones WHERE id=1", "East")
	jwrWant(t, h.state(), "1", "lastPendingCommandCount")
	h.check("SELECT count(*) FROM applied_commands WHERE result='APPLIED' AND binding_hash IS NULL AND intent_hash IS NULL AND effect_key IS NULL", "1")
	first := jwrDB(t, h.b, "SELECT payload_json FROM command_ack_outbox")
	h.flushAcks(cfTransport(func(req *http.Request) (*http.Response, error) {
		body := cycleBody(t, req)
		jwrWant(t, body, "["+first+"]", "acks")
		return cycleReply(200, `{"results":[{"commandId":1,"status":"ACKED"}]}`), nil
	}))
	h.check("SELECT count(*) FROM command_ack_outbox WHERE delivered_at IS NOT NULL", "1")
	h.dispatch(msg, msg)
	h.check("SELECT payload_json FROM command_ack_outbox WHERE delivered_at IS NULL", first)
	h.check("SELECT count(*) FROM applied_commands", "1")
	h.check("SELECT count(*) FROM sync_outbox WHERE op='ZONE_UPSERTED'", "1")
	h.run(cfTransport(func(req *http.Request) (*http.Response, error) {
		events := cycleBody(t, req).Get("events").List
		if len(events) != 1 {
			t.Fatal("unexpected event count", len(events))
		}
		jwrWant(t, events[0], `"East"`, "payload", "name")
		return cycleReply(200, fmt.Sprintf(`{"results":[{"eventUuid":%q,"status":"APPLIED"}]}`, events[0].Get("eventUuid").MustString())), nil
	}))
	jwrWant(t, h.state(), "0", "pendingOutboxCount")
}

func TestSyncDispatchScopedGrants(t *testing.T) {
	for _, kind := range []string{"zone", "plot"} {
		h := refreshRig(t)
		if kind == "plot" {
			jwrSend(t, h.b, "POST", jwrPlots, h.admin, jwrPlotBody(jwrPlotA, 0, "A", ""), 201)
		}
		check := func(want string) { jwrWant(t, h.request(t, "GET", "/api/me", h.collab, "", 200), want, kind+"_uuids") }
		check("[]")
		h.dispatch(dispatchAssignment(1, kind, false))
		target := jwrZoneA
		if kind == "plot" {
			target = jwrPlotA
		}
		check(`["` + target + `"]`)
		h.dispatch(dispatchAssignment(2, kind, false))
		h.ackField(2, "duplicate", "1")
		h.ackField(2, "commandId", "2")
		h.check("SELECT count(*) FROM applied_commands", "1")
		if kind == "zone" {
			h.dispatch(dispatchName(3, false, grantUser, "Allowed"))
			h.ackField(3, "status", "ACKED")
		} else {
			jwrWant(t, h.request(t, "PUT", jwrPlots+"/"+jwrPlotA, h.collab, jwrPlotBody(jwrPlotA, 1, "B", ""), 404), `"journal_module_disabled"`, "error")
		}
		h.dispatch(dispatchAssignment(4, kind, true))
		check("[]")
		if kind == "zone" {
			h.dispatch(dispatchName(5, false, grantUser, "Denied"))
			h.ackField(5, "reason", "forbidden")
			h.check("SELECT name FROM irrigation_zones WHERE id=1", "Allowed")
		}
		op := "USER_" + strings.ToUpper(kind) + "_ASSIGNMENT"
		h.check("SELECT group_concat(op,',') FROM (SELECT op FROM sync_outbox WHERE aggregate_key='"+dispatchGrant+"' ORDER BY sync_version)", op+"_UPSERTED,"+op+"_DELETED")
	}
}

func dispatchUser(id, base int, uuid, name, role, extra string) string {
	return dispatchMsg(id, "UPSERT_SCOPED_USER", fmt.Sprintf(`"effect_key":"scoped_user:%s:%d","user":{"user_uuid":%q,"gateway_device_eui":%q,"username":%q,"role":%q,"base_sync_version":%d%s}`, uuid, base, uuid, jwrTestGateway, name, role, base, extra))
}

func TestSyncDispatchAccounts(t *testing.T) {
	h := refreshRig(t)
	hash := "$2b$10$" + strings.Repeat("a", 53)
	next := "$2b$10$" + strings.Repeat("b", 53)
	h.dispatch(dispatchUser(1, 0, dispatchTrace, "seedling", "researcher", `,"password_hash":"`+hash+`"`))
	h.ackField(1, "result", "APPLIED")
	h.ackField(1, "resourceUuid", dispatchTrace)
	h.dispatch(dispatchMsg(2, "RESET_SCOPED_USER_PASSWORD", fmt.Sprintf(`"effect_key":"scoped_user_password:%s:1","user_uuid":%q,"password_hash":%q,"base_sync_version":1`, dispatchTrace, dispatchTrace, next)))
	h.check("SELECT count(*) FROM users WHERE sync_version=2 AND password_hash='"+next+"'", "1")
	h.dispatch(dispatchUser(3, 2, dispatchTrace, "seedling", "viewer", `,"disabled_at":"2026-01-01"`))
	h.ackField(3, "appliedSyncVersion", "3")
	aaEvents(t, h.grantFixture, dispatchTrace, "1/researcher/0,2/researcher/0,3/viewer/1")
	h.check("SELECT count(*) FROM command_ack_outbox WHERE payload_json LIKE '%$2b$%'", "0")
	h.check("SELECT count(*) FROM applied_commands WHERE result_detail LIKE '%$2b$%'", "0")
}

func TestSyncDispatchRefusals(t *testing.T) {
	h := refreshRig(t)
	h.dispatch(dispatchUser(1, 1, grantAdmin, "farmer", "viewer", ""), dispatchUser(2, 7, grantUser, "collab", "admin", ""), dispatchUser(3, 0, dispatchTrace, "new", "viewer", ""))
	h.ackField(1, "reason", "Cannot disable or demote the last enabled admin")
	h.ackField(2, "result", "CONFLICT")
	h.ackField(2, "appliedSyncVersion", "1")
	h.ackField(3, "reason", "New scoped user requires password_hash")
	h.check("SELECT count(*) FROM users WHERE role='admin' AND disabled_at IS NULL", "1")
	h.dispatch(strings.Replace(dispatchAssignment(4, "zone", false), jwrTestGateway, dispatchDevice, 1))
	h.ackField(4, "result", "REJECTED_PERMANENT")
	h.check("SELECT count(*) FROM user_zone_assignments", "0")
}

func TestSyncDispatchRename(t *testing.T) {
	h := refreshRig(t)
	h.b.historyExec(t, `INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,gateway_device_eui,created_at,updated_at) VALUES('`+dispatchDevice+`','old','DRAGINO_LSN50',1,1,'`+jwrTestGateway+`','a','a')`)
	h.dispatch(dispatchName(1, true, grantUser, "No"), dispatchName(2, true, grantAdmin, "North sensor"), dispatchName(3, true, grantAdmin, "North sensor"))
	h.ackField(1, "reason", "forbidden")
	h.ackField(2, "status", "ACKED")
	h.ackField(3, "appliedSyncVersion", jwrDB(t, h.b, "SELECT json_extract(payload_json,'$.appliedSyncVersion') FROM command_ack_outbox WHERE command_id='2'"))
	h.dispatch(strings.Replace(dispatchName(4, true, grantAdmin, "Older"), "2026-01-01", "2025-01-01", 1))
	h.ackField(4, "reason", "superseded")
	h.check("SELECT name FROM devices WHERE deveui='"+dispatchDevice+"'", "North sensor")
	t.Setenv("OSI_SCOPED_ACCESS", "0")
	h.dispatch(dispatchName(5, false, grantUser, "No"), dispatchName(6, false, grantAdmin, "Yes"))
	h.ackField(5, "reason", "forbidden")
	h.ackField(6, "result", "APPLIED")
	h.b.historyExec(t, "UPDATE users SET disabled_at='x' WHERE id=2")
	h.dispatch(dispatchName(7, false, grantUser, "Disabled"))
	h.ackField(7, "reason", "actor_missing_or_disabled")
}

func TestSyncDispatchUnsupported(t *testing.T) {
	h := refreshRig(t)
	for _, kind := range []string{"UNCLAIM_DEVICE", "UPSERT_DEVICE_FLAGS", "UPSERT_IRRIGATION_POLICY", "UNKNOWN_WATERMARK_COMMAND", "UPSERT_JOURNAL_ENTRY", "WORK_REQUEST_STATUS", "OPEN_FOR_DURATION", "REBOOT", "UNKNOWN"} {
		h.dispatch(dispatchMsg(1, kind, `"commandType":"UPSERT_ZONE_NAME"`))
	}
	h.dispatch(dispatchName(0, false, grantAdmin, "bad"), strings.Replace(dispatchAssignment(2, "zone", false), "scoped_zone_assignment", "bad", 1))
	for _, table := range []string{"applied_commands", "command_ack_outbox", "sync_inbox"} {
		h.check("SELECT count(*) FROM "+table, "0")
	}
	h.check("SELECT name FROM irrigation_zones WHERE id=1", "North")
}

func TestSyncDispatchProtectedReplay(t *testing.T) {
	h := refreshRig(t)
	h.b.historyExec(t, `INSERT INTO applied_commands(command_id,device_eui,command_type,applied_at,result,result_detail,binding_hash,intent_hash)
 VALUES('1','`+jwrTestGateway+`','UPSERT_ZONE_NAME','a','APPLIED','{}','bound',NULL),('2','`+jwrTestGateway+`','UPSERT_ZONE_NAME','a','APPLIED','{}',NULL,'intent'),('3','`+jwrTestGateway+`','SET_WATERMARK_CALIBRATION','a','APPLIED','{}','protected','intent')`)
	h.dispatch(dispatchName(1, false, grantAdmin, "changed"), dispatchName(2, false, grantAdmin, "changed"), dispatchName(3, false, grantAdmin, "changed"), dispatchMsg(3, "SET_WATERMARK_CALIBRATION", `"effect_key":"other"`))
	h.check("SELECT count(*) FROM applied_commands", "3")
	h.check("SELECT count(*) FROM command_ack_outbox", "0")
	h.check("SELECT name FROM irrigation_zones WHERE id=1", "North")
}

func TestSyncDispatchPeerFence(t *testing.T) {
	h := refreshRig(t)
	msg := dispatchName(1, false, grantAdmin, "West")
	poll := h.poll(cycleAnswer(200, "["+msg+"]"))
	apply := func() {
		if err := h.b.dispatchCommands(t.Context(), poll, h.commandClock); err != nil {
			t.Fatal(err)
		}
	}
	change := func(id string) {
		historyRun(t, h.b, "UPDATE users SET cloud_user_id="+id+" WHERE id=1", "UPDATE sync_link_state SET cloud_user_id='"+id+"'")
	}
	change("43")
	apply()
	h.check("SELECT count(*) FROM applied_commands", "0")
	change("42")
	marker := imagePath(statsRestartPath)
	if err := os.MkdirAll(filepath.Dir(marker), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(marker, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	apply()
	h.check("SELECT count(*) FROM applied_commands", "0")
	t.Setenv("OSI_EDGE_DATA_ROOT", t.TempDir())
	apply()
	h.check("SELECT count(*) FROM applied_commands", "1")
	change("43")
	h.dispatch(msg)
	h.flushAcks(cfTransport(cycleUnexpected))
	h.check("SELECT count(*) FROM command_ack_outbox WHERE delivered_at IS NULL", "1")
	change("42")
	h.refresh(cycleAnswer(200, refreshOK), jsvalue.Value{})
	h.flushAcks(cycleAnswer(200, `{"results":[{"commandId":1,"status":"ACKED"}]}`))
	h.check("SELECT count(*) FROM command_ack_outbox WHERE delivered_at IS NOT NULL", "1")
}

func TestSyncDispatchRollback(t *testing.T) {
	for _, op := range []string{"UPDATE ON irrigation_zones", "INSERT ON sync_outbox", "INSERT ON applied_commands", "INSERT ON command_ack_outbox"} {
		h := refreshRig(t)
		h.b.historyExec(t, "CREATE TRIGGER dispatch_fail BEFORE "+op+" BEGIN SELECT RAISE(ABORT,'forced'); END")
		msg := dispatchName(1, false, grantAdmin, "West")
		poll := h.poll(cycleAnswer(200, "["+msg+"]"))
		before := jwrDB(t, h.b, "SELECT count(*) FROM sync_outbox")
		if err := h.b.dispatchCommands(t.Context(), poll, h.commandClock); err == nil {
			t.Fatalf("expected rollback on %s", op)
		}
		h.check("SELECT count(*) FROM sync_outbox", before)
		h.check("SELECT count(*) FROM applied_commands", "0")
		h.check("SELECT count(*) FROM command_ack_outbox", "0")
		h.check("SELECT name FROM irrigation_zones WHERE id=1", "North")
		h.b.historyExec(t, "DROP TRIGGER dispatch_fail")
		h.dispatch(msg)
		h.ackField(1, "result", "APPLIED")
	}
}

func TestSyncDispatchLegacyReceipt(t *testing.T) {
	h := refreshRig(t)
	h.b.historyExec(t, `INSERT INTO applied_commands(command_id,device_eui,command_type,applied_at,result,result_detail)
 VALUES('1','`+jwrTestGateway+`','UPSERT_ZONE_NAME','old','APPLIED','{"target":"prior"}')`)
	h.dispatch(dispatchName(1, false, grantAdmin, "Do not apply"))
	h.ackField(1, "duplicate", "1")
	h.ackField(1, "status", "ACKED")
	h.ackField(1, "target", "prior")
	h.ackField(1, "appliedAt", "old")
	h.check("SELECT name FROM irrigation_zones WHERE id=1", "North")
}
