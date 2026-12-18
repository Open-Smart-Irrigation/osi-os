package main

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

const (
	revisionLocation = "UPSERT_DEVICE_INSTALLATION_LOCATION"
	revisionRadio    = "UPSERT_DEVICE_RADIO_CONFIGURATION"
)

func revisionMsg(id int, kind string, rev, base int) string {
	prefix, fields := "device_installation_location", `"latitude":47.5,"longitude":-8`
	if kind == revisionRadio {
		prefix, fields = "device_radio_configuration", `"txPowerDbm":14,"antennaGainDbi":2.5`
	}
	prior, tail := "null", "initial"
	if base != 0 {
		tail = networkWriteRevisionID(base)
		prior = fmt.Sprintf("%q", tail)
	}
	uuid := networkWriteRevisionID(rev)
	return dispatchMsg(id, kind, fmt.Sprintf(`"revision_uuid":%q,"base_revision_uuid":%s,"installation_uuid":%q,"actor_user_uuid":%q,"device_eui":%q,"effect_key":"%s:%s:%s","values":{"effectiveFrom":"2020-05-01T10:00:00Z",%s}`, uuid, prior, grantAdmin, grantAdmin, membershipSensor, prefix, uuid, tail, fields))
}

func TestSyncRevisionRoundtrip(t *testing.T) {
	for _, kind := range []string{revisionLocation, revisionRadio} {
		h := membershipRig(t, false)
		msg := revisionMsg(1, kind, 1, 0)
		h.dispatch(msg)
		h.ackField(1, "status", "ACKED")
		h.ackField(1, "appliedSyncVersion", "1")
		h.ackField(1, "duplicate", "0")
		h.check("SELECT count(*) FROM applied_commands WHERE originator='cloud' AND binding_hash IS NULL AND intent_hash IS NULL AND device_eui='"+jwrTestGateway+"' AND result='APPLIED'", "1")
		jwrWant(t, h.state(), "1", "lastPendingCommandCount")
		route, field, value, op := "installation-location", "longitude", "-8", "DEVICE_INSTALLATION_LOCATION_REVISED"
		if kind == revisionRadio {
			route, field, value, op = "radio-configuration", "tx_power_dbm", "14", "DEVICE_RADIO_CONFIGURATION_REVISED"
		}
		read := h.request(t, "GET", networkWritePath(membershipSensor, route), h.admin, "", 200)
		jwrWant(t, read, fmt.Sprintf("%q", networkWriteRevisionID(1)), "revisionUuid")
		jwrWant(t, read, value, field)
		h.check("SELECT op FROM sync_outbox", op)
		first := jwrDB(t, h.b, "SELECT payload_json FROM command_ack_outbox")
		h.flushAcks(cfTransport(func(req *http.Request) (*http.Response, error) {
			jwrWant(t, cycleBody(t, req), "["+first+"]", "acks")
			return cycleReply(200, `{"results":[{"commandId":1,"status":"ACKED"}]}`), nil
		}))
		h.check("SELECT count(*) FROM command_ack_outbox WHERE delivered_at IS NOT NULL", "1")
		h.dispatch(msg, msg)
		h.check("SELECT payload_json FROM command_ack_outbox WHERE delivered_at IS NULL", first)
		h.check("SELECT count(*) FROM applied_commands", "1")
		h.run(cfTransport(func(req *http.Request) (*http.Response, error) {
			events := cycleBody(t, req).Get("events").List
			if len(events) != 1 {
				t.Fatal("expected one revision event")
			}
			jwrWant(t, events[0], value, "payload", field)
			jwrWant(t, events[0], fmt.Sprintf("%q", networkWriteRevisionID(1)), "payload", "revision_uuid")
			return cycleReply(200, fmt.Sprintf(`{"results":[{"eventUuid":%q,"status":"APPLIED"}]}`, events[0].Get("eventUuid").MustString())), nil
		}))
		jwrWant(t, h.state(), "0", "pendingOutboxCount")
	}
}

func TestSyncRevisionReplayAndChain(t *testing.T) {
	for _, kind := range []string{revisionLocation, revisionRadio} {
		h := membershipRig(t, false)
		h.dispatch(revisionMsg(1, kind, 1, 0), revisionMsg(2, kind, 1, 0))
		h.ackField(2, "result", "APPLIED")
		h.ackField(2, "duplicate", "1")
		h.ackField(2, "appliedSyncVersion", "1")
		h.dispatch(strings.Replace(revisionMsg(3, kind, 1, 0), "2020-05", "2020-06", 1), revisionMsg(4, kind, 2, 0))
		h.ackField(3, "reason", "revision UUID payload mismatch")
		h.ackField(4, "reason", "stale base revision")
		h.check("SELECT count(*) FROM applied_commands WHERE result='CONFLICT'", "2")
		h.check("SELECT count(*) FROM sync_outbox", "1")
		corrected := strings.Replace(revisionMsg(5, kind, 2, 1), `"values":{`, `"values":{"supersedesRevisionUuid":"`+networkWriteRevisionID(1)+`",`, 1)
		h.dispatch(corrected, revisionMsg(6, kind, 3, 1))
		h.ackField(5, "appliedSyncVersion", "2")
		h.ackField(6, "status", "CONFLICT")
		h.check("SELECT json_extract(payload_json,'$.supersedes_revision_uuid') FROM sync_outbox WHERE sync_version=2", networkWriteRevisionID(1))
		h.check("SELECT count(*) FROM sync_outbox", "2")
	}
}

func TestSyncRevisionScope(t *testing.T) {
	h := membershipRig(t, false)
	other := func(id int) string {
		return strings.Replace(revisionMsg(id, revisionRadio, 1, 0), `"actor_user_uuid":"`+grantAdmin, `"actor_user_uuid":"`+grantUser, 1)
	}
	h.dispatch(other(1))
	h.ackField(1, "reason", "device not found")
	grant := h.create(t)
	h.dispatch(other(2))
	h.ackField(2, "result", "APPLIED")
	h.revoke(t, grant)
	h.dispatch(other(3))
	h.ackField(3, "reason", "device not found")
	h.b.historyExec(t, "UPDATE users SET role='viewer' WHERE id=2")
	h.dispatch(strings.ReplaceAll(other(4), membershipSensor, membershipStation))
	h.ackField(4, "reason", "actor cannot change installation")
	t.Setenv("OSI_SCOPED_ACCESS", "0")
	h.dispatch(other(5))
	h.ackField(5, "duplicate", "1")
	h.b.historyExec(t, "UPDATE users SET disabled_at='2026-01-01' WHERE id=2")
	h.dispatch(other(6))
	h.ackField(6, "reason", "actor account disabled or missing")
	h.check("SELECT actor_user_uuid FROM device_radio_configuration_revisions", grantUser)
}

func TestSyncRevisionValidation(t *testing.T) {
	h := membershipRig(t, false)
	cases := [][3]string{
		{dispatchTrace, "bad", "invalid revision command identity"},
		{membershipSensor, "bad", "invalid device or actor identity"},
		{`"base_revision_uuid":null,`, "", "base_revision_uuid must be present"},
		{"device_installation_location:", "bad:", "revision effect binding mismatch"},
		{`"values":`, `"ignored":`, "revision values required"},
		{`"installation_uuid":"` + grantAdmin, `"installation_uuid":"` + jwrZoneB, "installation identity mismatch"},
		{`"latitude":47.5`, `"latitude":91`, "latitude is invalid"},
		{`"actor_user_uuid":"` + grantAdmin, `"actor_user_uuid":"` + jwrZoneC, "actor account disabled or missing"},
	}
	for i, tc := range cases {
		h.dispatch(strings.Replace(revisionMsg(i+1, revisionLocation, 1, 0), tc[0], tc[1], 1))
		h.ackField(i+1, "result", "REJECTED_PERMANENT")
		h.ackField(i+1, "reason", tc[2])
	}
	h.dispatch(revisionMsg(9, revisionLocation, 2, 1))
	h.ackField(9, "status", "CONFLICT")
	h.ackField(9, "reason", "base revision does not exist")
	h.b.historyExec(t, "UPDATE devices SET gateway_device_eui='"+networkWriteOtherGateway+"' WHERE name='Probe'")
	h.b.historyExec(t, "DELETE FROM sync_outbox")
	h.dispatch(revisionMsg(10, revisionLocation, 1, 0))
	h.ackField(10, "reason", "device gateway assignment mismatch")
	h.check("SELECT count(*) FROM device_installation_location_revisions", "0")
	h.check("SELECT count(*) FROM sync_outbox", "0")
}

func TestSyncRevisionRollback(t *testing.T) {
	for _, table := range []string{"device_installation_location_revisions", "sync_outbox", "applied_commands", "command_ack_outbox"} {
		h := membershipRig(t, false)
		h.b.historyExec(t, "CREATE TRIGGER revision_fail BEFORE INSERT ON "+table+" BEGIN SELECT RAISE(ABORT,'stale base revision'); END")
		msg := revisionMsg(1, revisionLocation, 1, 0)
		poll := h.poll(cycleAnswer(200, "["+msg+"]"))
		if err := h.b.dispatchCommands(t.Context(), poll, h.commandClock); err == nil {
			t.Fatalf("expected storage failure on %s", table)
		}
		for _, name := range []string{"device_installation_location_revisions", "sync_outbox", "applied_commands", "command_ack_outbox"} {
			h.check("SELECT count(*) FROM "+name, "0")
		}
		h.b.historyExec(t, "DROP TRIGGER revision_fail")
		h.dispatch(msg)
		h.ackField(1, "result", "APPLIED")
	}
}

func TestSyncRevisionIsolation(t *testing.T) {
	h := membershipRig(t, false)
	h.b.historyExec(t, "UPDATE users SET user_uuid='"+networkWriteAdminHex+"' WHERE id=2")
	msg := strings.Replace(revisionMsg(1, revisionLocation, 1, 0), `"actor_user_uuid":"`+grantAdmin, `"actor_user_uuid":"`+networkWriteAdminHex, 1)
	h.dispatch(strings.Replace(msg, membershipSensor, membershipStation, 1))
	h.check("SELECT actor_user_uuid FROM device_installation_location_revisions", networkWriteAdminHex)
	h.b.historyExec(t, "DELETE FROM command_ack_outbox")
	h.dispatch(revisionMsg(1, revisionRadio, 1, 0), dispatchMsg(1, "SET_WATERMARK_CALIBRATION", `"unknown":true`))
	h.check("SELECT count(*) FROM command_ack_outbox", "0")
	h.check("SELECT count(*) FROM applied_commands", "1")
	h.check("SELECT count(*) FROM device_radio_configuration_revisions", "0")
}

func TestSyncRevisionConcurrentBase(t *testing.T) {
	h := membershipRig(t, false)
	h.dispatch(revisionMsg(1, revisionRadio, 1, 0))
	start := make(chan struct{})
	done := make(chan error, 2)
	for _, id := range []int{2, 3} {
		poll := h.poll(cycleAnswer(200, "["+revisionMsg(id, revisionRadio, id, 1)+"]"))
		go func() {
			<-start
			done <- h.b.dispatchCommands(t.Context(), poll, h.commandClock)
		}()
	}
	close(start)
	for range 2 {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	h.check("SELECT count(*) FROM device_radio_configuration_revisions WHERE revision_no=2 AND base_revision_uuid='"+networkWriteRevisionID(1)+"'", "1")
	h.check("SELECT count(*) FROM applied_commands WHERE result='CONFLICT'", "1")
	h.check("SELECT count(*) FROM command_ack_outbox", "3")
	h.check("SELECT count(*) FROM sync_outbox", "2")
}
