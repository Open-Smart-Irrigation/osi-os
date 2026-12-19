package main

// Item 5 review follow-up (Neon B3): a stored STREGA row whose EUI is not 16
// hex digits. devices.deveui has no CHECK, so a legacy row can hold one. In
// 0.9 every bridge applier reaches dispatch.js normalizeDevice before its
// first write (withValveWriter, or the plan writers' own withValveWriter
// after getDevice), which throws "device_eui must be a 16-character
// hexadecimal EUI" (dispatch.js:56-60 at de8abaa0). liveCloudCommand answers
// FAILED with that message (live-transport.js:646-647) and Queue REST
// Command ACK keeps it retryable, with no ledger row
// (osi-command-ledger/index.js:892-908). Stock polls on a disposable
// database; the device service is the loopback fake.

import (
	"strconv"
	"strings"
	"testing"
)

const legacyValve = "A84041000000000Z"

func TestSyncPendingStockBridgeLegacyEUI(t *testing.T) {
	const schedule = "33333333-4444-4555-8666-777777777777"
	const event = "cccccccc-dddd-4eee-8fff-000000000000"
	seed := []string{
		`INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,gateway_device_eui,created_at,updated_at) VALUES('` + legacyValve + `','Legacy','STREGA_VALVE',1,1,'0016C001F1000001','2026-01-01','2026-01-01')`,
		`INSERT INTO valve_schedules(schedule_uuid,device_eui,kind,fire_at,duration_minutes,timezone,once_state) VALUES('` + schedule + `','` + legacyValve + `','ONCE','2030-01-01T12:00:00.000Z',20,'UTC','PENDING')`,
	}
	effects := `SELECT (SELECT group_concat(schedule_uuid||':'||kind||':'||coalesce(deleted_at,'-')||':'||duration_minutes,',') FROM valve_schedules)||' '||
coalesce((SELECT group_concat(device_eui||':'||coalesce(default_open_minutes,'-')||':'||coalesce(scheduler_status,'-'),',') FROM valve_settings),'-')||' '||
(SELECT count(*) FROM valve_schedule_pushes)||' '||(SELECT count(*) FROM applied_commands)`
	cases := []struct{ kind, payload string }{
		{"UPSERT_VALVE_SCHEDULE", `"schedule_uuid":"44444444-5555-4666-8777-888888888888","kind":"ONCE","fire_at":"2030-01-02T06:00:00Z","duration_minutes":20`},
		{"UPSERT_VALVE_SCHEDULE", `"schedule_uuid":"` + schedule + `","kind":"ONCE","fire_at":"2030-01-02T06:00:00Z","duration_minutes":25`},
		{"DELETE_VALVE_SCHEDULE", `"schedule_uuid":"` + schedule + `"`},
		{"UPSERT_VALVE_SETTINGS", `"default_open_minutes":7`},
		{"RESEND_VALVE_PLAN", ``},
		{"SET_VALVE_SCHEDULER_STATUS", `"status":"DEACTIVATED"`},
	}
	for i, c := range cases {
		t.Run(c.kind+"/"+string(rune('a'+i)), func(t *testing.T) {
			h := membershipRig(t, false)
			historyRun(t, h.b, seed...)
			radio := startStockRadio(t)
			id := 501 + i
			fields := `"device_eui":"` + legacyValve + `"`
			if c.payload != "" {
				fields += "," + c.payload
			}
			idText := strconv.Itoa(id)
			item := `{"commandId":` + idText + `,"commandType":"` + c.kind + `","eventUuid":"e` + idText + `","payload":{` + fields + `}}`
			before := jwrDB(t, h.b, effects)
			published := stockPoll(h, item)
			stockCalls(t, radio, nil)
			h.check(effects, before)
			durable := bridgeRetryable(idText, c.kind, invalidValveEUIMessage)
			if len(published) != 2 || published[0] != bridgeRaw(idText, c.kind, "FAILED", `"`+invalidValveEUIMessage+`"`, "null") || published[1] != stockAckTopic+durable {
				t.Fatalf("answers %q", published)
			}
			h.check(pendingAck(idText), durable)
		})
	}
	// A cancel naming the legacy valve's pending open stops at the bound
	// admission ("invalid device"), before the bridge, on the first poll and
	// on the redelivery: no effect and no answer, so the cloud lease expires.
	// 0.9 answers it: an ordinary cancel there reads and flushes the queue
	// through the ChirpStack client with the raw EUI (cancel.js:500, :325-344;
	// the client only trims and uppercases, osi-chirpstack-helper
	// index.js:698,714), so its answer is ChirpStack's text. Only a cancel
	// involving conditional irrigation reaches flushValveQueue and the message
	// above. Known difference, kept (CTO 6dd8e73, option A).
	t.Run("CANCEL_VALVE_ACTUATION", func(t *testing.T) {
		h := membershipRig(t, false)
		historyRun(t, h.b, seed...)
		historyRun(t, h.b, strings.Replace(strings.Replace(editPending, ",11,", ",1,", 1), membershipValve, legacyValve, -1))
		radio := startStockRadio(t)
		item := `{"commandId":520,"commandType":"CANCEL_VALVE_ACTUATION","eventUuid":"` + event + `","effectKey":"irrigation:manual:` + legacyValve + `:cloud:` + event + `","leasedToGateway":"` + jwrTestGateway + `","payload":{"device_eui":"` + legacyValve + `","expectation_id":"pending"}}`
		state := effects + "||' '||(SELECT group_concat(reconciliation_state) FROM valve_actuation_expectations)||' '||(SELECT count(*) FROM command_ack_outbox)"
		before := jwrDB(t, h.b, state)
		for poll := range 2 {
			if published := stockPoll(h, item); len(published) != 0 {
				t.Fatalf("poll %d answers %q", poll, published)
			}
			stockCalls(t, radio, nil)
			h.check(state, before)
		}
	})
}

// A fresh, unprotected cancel whose payload EUI is not canonical, or that has
// no effect key, stops at the strict bound admission (sync_bound_delivery.go)
// on every poll: no answer, no device service call and no write, so the cloud
// lease expires; no speculative ACK. 0.9 dispatches every fresh cancel, because
// a failed effect binding only skips its replay lookup (index.js:729,801) and
// CANCEL has no expiry (index.js:601); its bridge then answers not_found,
// no_active_actuation or ChirpStack's text, or cancels a lowercase or keyless
// delivery. Known difference, kept (CTO 6dd8e73, option A). The canonical
// control answers as 0.9 does: one queue read, SUCCESS, APPLIED, CANCELLED.
func TestSyncPendingStockCancelAdmission(t *testing.T) {
	const event = "3f0c2d1e-5a6b-4c7d-8e9f-0a1b2c3d4e5f"
	legacyRow := `INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,gateway_device_eui,created_at,updated_at) VALUES('` + legacyValve + `','Legacy','STREGA_VALVE',1,1,'0016C001F1000001','2026-01-01','2026-01-01')`
	state := `SELECT coalesce((SELECT group_concat(reconciliation_state) FROM valve_actuation_expectations),'-')||' '||(SELECT count(*) FROM applied_commands)||' '||(SELECT count(*) FROM command_ack_outbox)||' '||(SELECT count(*) FROM valve_schedule_pushes)`
	cases := []struct {
		name, payloadEUI, keyEUI, expectation string
		seed                                  []string
	}{
		{"legacy-idle", legacyValve, legacyValve, ``, []string{legacyRow}},
		{"unknown", "ZZZZ", "ZZZZ", ``, nil},
		{"lowercase", strings.ToLower(membershipValve), membershipValve, `,"expectation_id":"pending"`, []string{editPending}},
		{"no-key", membershipValve, "", `,"expectation_id":"pending"`, []string{editPending}},
		{"canonical-control", membershipValve, membershipValve, `,"expectation_id":"pending"`, []string{editPending}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := membershipRig(t, false)
			if len(c.seed) > 0 {
				historyRun(t, h.b, c.seed...)
			}
			radio := startStockRadio(t)
			key := `"effectKey":"irrigation:manual:` + c.keyEUI + `:cloud:` + event + `",`
			if c.keyEUI == "" {
				key = ""
			}
			item := `{"commandId":520,"commandType":"CANCEL_VALVE_ACTUATION","eventUuid":"` + event + `",` + key + `"leasedToGateway":"` + jwrTestGateway + `","payload":{"device_eui":"` + c.payloadEUI + `"` + c.expectation + `}}`
			before := jwrDB(t, h.b, state)
			if c.name == "canonical-control" {
				published := stockPoll(h, item)
				stockCalls(t, radio, []string{"get " + membershipValve})
				raw := stockAckTopic + `{"commandId":520,"eventUuid":"` + event + `","aggregateType":null,"aggregateKey":null,"appliedSyncVersion":null,"commandType":"CANCEL_VALVE_ACTUATION","result":"SUCCESS","error":null,"reason":null}`
				durable := `{"commandId":520,"eventUuid":"` + event + `","aggregateType":null,"aggregateKey":null,"commandType":"CANCEL_VALVE_ACTUATION","status":"ACKED","result":"APPLIED","appliedAt":"2026-01-02T12:00:00.000Z","requestedSyncVersion":null,"appliedSyncVersion":null,"duplicate":false,"reason":null,"detail":null}`
				if len(published) != 2 || published[0] != raw || published[1] != stockAckTopic+durable {
					t.Fatalf("answers %q", published)
				}
				h.check(state, "CANCELLED 1 1 0")
				return
			}
			for poll := range 2 {
				if published := stockPoll(h, item); len(published) != 0 {
					t.Fatalf("poll %d answers %q", poll, published)
				}
				stockCalls(t, radio, nil)
				h.check(state, before)
			}
		})
	}
}
