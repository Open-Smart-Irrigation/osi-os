package main

import (
	"database/sql"
	"errors"
	"strings"
	"testing"

	"osi-edge/internal/jsvalue"
)

const stationRow = "SELECT json_array(user_id,irrigation_zone_id,sync_version,gateway_device_eui) FROM devices WHERE deveui='A840410000000003'"
const stationLinks = "SELECT count(*) FROM weather_station_zones WHERE deveui='A840410000000003'"
const stationState = "SELECT json_array(sync_version,last_applied_at) FROM weather_station_zone_state WHERE deveui='A840410000000003'"
const stationPair = "INSERT INTO weather_station_zones(deveui,zone_id) VALUES('A840410000000003',1)"
const stationBoth = stationPair + ",('A840410000000003',2)"
const stationPrior = "INSERT INTO weather_station_zone_state(deveui,sync_version,last_applied_at) VALUES('A840410000000003',8,'prior')"
const stationPrimary = "UPDATE devices SET irrigation_zone_id=1 WHERE deveui='A840410000000003'"

type stationUnclaimRig struct {
	*cycleRig
	input stationUnclaim
	held  map[string]struct{}
}

func newStationUnclaim(t *testing.T, setup ...string) *stationUnclaimRig {
	t.Helper()
	h := membershipRig(t, false)
	historyRun(t, h.b, setup...)
	h.b.historyExec(t, "DELETE FROM sync_outbox")
	return &stationUnclaimRig{h, stationUnclaim{eui: membershipStation, gateway: jwrTestGateway, expectedOwner: sql.NullInt64{Int64: 1, Valid: true}, target: 2, now: h.now}, map[string]struct{}{membershipValve: {}}}
}

func (h *stationUnclaimRig) runStation() (out stationDecision, err error) {
	ctx := h.t.Context()
	h.b.writes.RLock()
	defer h.b.writes.RUnlock()
	unlock, err := h.b.valves.lockPolicy(ctx, h.held)
	if err != nil {
		return out, err
	}
	defer unlock()
	err = h.b.db.withImmediateTx(ctx, func(tx *farmConn) (failure error) {
		defer jsvalue.CatchConversion(&failure)
		out, failure = h.input.applyTx(ctx, tx, h.held)
		return failure
	})
	return
}

func (h *stationUnclaimRig) decide(result, code string, version float64) stationDecision {
	h.t.Helper()
	before := jwrDB(h.t, h.b, "SELECT total_changes()")
	out, err := h.runStation()
	if err != nil || out.result != result || out.code != code || out.version != version || out.hold != "" {
		h.t.Fatal(out.result, out.code, out.version, out.hold, err)
	}
	if result != "APPLIED" || out.duplicate {
		h.check("SELECT total_changes()", before)
	}
	for _, table := range []string{"applied_commands", "command_ack_outbox", "sync_inbox"} {
		h.check("SELECT count(*) FROM "+table, "0")
	}
	return out
}

func TestSyncStationUnclaimOrdered(t *testing.T) {
	h := newStationUnclaim(t, stationPrimary, stationBoth, stationPrior,
		`INSERT INTO devices(deveui,name,type_id,user_id,created_at,updated_at) VALUES('A840410000000005','Other','SENSECAP_S2120',1,'a','a')`,
		`INSERT INTO weather_station_zones(deveui,zone_id) VALUES('A840410000000005',2)`)
	out := h.decide("APPLIED", "", 2)
	if out.duplicate {
		t.Fatal("unexpected replay")
	}
	h.check(stationRow, `[null,null,2,"0016C001F1000001"]`)
	h.check(stationLinks, "0")
	h.check(stationState, "[9,null]")
	h.check("SELECT deveui FROM weather_station_zones", "A840410000000005")
	h.check("SELECT count(*) FROM irrigation_zones WHERE id IN (1,2)", "2")
	jwrWant(t, h.state(), "2", "pendingOutboxCount")
	body, ids, err := buildOutboxBatch(t.Context(), h.b.db, outboxPeer{gateway: jwrTestGateway}, false, h.now)
	if err != nil || len(ids.List) != 2 {
		t.Fatal(err, len(ids.List))
	}
	events := jwoTestParse(t, string(body)).Get("events").List
	jwrWant(t, events[0], `"WEATHER_STATION_ZONES_REPLACED"`, "op")
	jwrWant(t, events[0], "[]", "payload", "zone_uuids")
	jwrWant(t, events[0], "9", "syncVersion")
	jwrWant(t, events[1], `"DEVICE_UNCLAIMED"`, "op")
	jwrWant(t, events[1], "2", "syncVersion")
	jwrWant(t, events[1], "null", "payload", "claimed_user_uuid")
	h.check("SELECT count(*) FROM sync_outbox WHERE delivered_at IS NULL", "2")
	if !h.decide("APPLIED", "", 2).duplicate {
		t.Fatal("missing equal replay")
	}
}

func TestSyncStationUnclaimBind(t *testing.T) {
	h := newStationUnclaim(t, stationPair, `UPDATE devices SET gateway_device_eui=NULL WHERE deveui='A840410000000003'`,
		`CREATE TEMP TRIGGER station_bound BEFORE INSERT ON sync_outbox WHEN NEW.op='WEATHER_STATION_ZONES_REPLACED' AND NOT EXISTS(SELECT 1 FROM devices WHERE deveui=NEW.aggregate_key AND user_id=1 AND gateway_device_eui='0016C001F1000001') BEGIN SELECT RAISE(ABORT,'not claimed and bound'); END`)
	h.decide("APPLIED", "", 2)
	h.check(stationState, "[1,null]")
	h.check(stationRow, `[null,null,2,"0016C001F1000001"]`)
	h.check("SELECT count(*) FROM sync_outbox WHERE op='WEATHER_STATION_ZONES_REPLACED' AND json_extract(payload_json,'$.zone_uuids')='[]'", "1")
}

func TestSyncStationUnclaimNoLinks(t *testing.T) {
	h := newStationUnclaim(t, stationPrior)
	h.decide("APPLIED", "", 2)
	h.check(stationState, `[8,"prior"]`)
	h.check("SELECT group_concat(op) FROM sync_outbox", "DEVICE_UNCLAIMED")
	h = newStationUnclaim(t)
	h.decide("APPLIED", "", 2)
	h.check("SELECT count(*) FROM weather_station_zone_state", "0")
}

func TestSyncStationUnclaimHold(t *testing.T) {
	for _, tc := range []struct{ sql, hold string }{
		{"DELETE FROM sync_link_state", "link_inactive"},
		{"UPDATE sync_link_state SET linked=0", "link_inactive"},
		{"UPDATE sync_link_state SET gateway_device_eui='0016C001F1000002'", "link_gateway_transition"},
		{"UPDATE sync_link_state SET link_attempt_json='{}'", "link_in_progress"},
		{"UPDATE devices SET type_id='KIWI_SENSOR' WHERE name='Station'", "type_changed_or_missing"},
		{"UPDATE devices SET deleted_at='gone' WHERE name='Station'", "type_changed_or_missing"},
	} {
		h := newStationUnclaim(t, tc.sql)
		before := jwrDB(t, h.b, "SELECT total_changes()")
		out, err := h.runStation()
		if err != nil || out.hold != tc.hold || out.result != "" {
			t.Fatal(tc.hold, out.hold, err)
		}
		h.check("SELECT total_changes()", before)
	}
}

func TestSyncStationUnclaimGateway(t *testing.T) {
	h := newStationUnclaim(t, stationBoth)
	h.b.historyExec(t, "UPDATE irrigation_zones SET gateway_device_eui='0016C001F1000002' WHERE id=2")
	h.decide("CONFLICT", "zone_gateway_mismatch", 1)
	h.b.historyExec(t, "UPDATE devices SET gateway_device_eui='0016C001F1000002' WHERE name='Station'")
	h.decide("CONFLICT", "device_gateway_mismatch", 1)
	h.b.historyExec(t, "UPDATE devices SET gateway_device_eui='bad' WHERE name='Station'")
	h.decide("CONFLICT", "invalid_gateway_binding", 1)
	h.check(stationLinks, "2")
}

func TestSyncStationUnclaimVersion(t *testing.T) {
	h := newStationUnclaim(t, stationPair, "UPDATE devices SET sync_version=4 WHERE name='Station'")
	h.decide("CONFLICT", "stale_sync_version", 4)
	h.input.target = 4
	h.decide("CONFLICT", "equal_version_postcondition_failed", 4)
	h.input.target = 6
	h.decide("CONFLICT", "version_gap", 4)
	h.input.target = 5
	h.input.expectedOwner.Int64 = 2
	h.decide("CONFLICT", "stale_device_state", 4)
	h.input.expectedOwner.Valid = false
	h.decide("CONFLICT", "stale_device_state", 4)
	h.b.historyExec(t, "UPDATE devices SET sync_version=-1 WHERE name='Station'")
	h.decide("REJECTED_PERMANENT", "invalid_version", 0)
}

func TestSyncStationUnclaimOrphan(t *testing.T) {
	h := newStationUnclaim(t, stationPair, "UPDATE devices SET user_id=NULL WHERE name='Station'")
	h.decide("CONFLICT", "orphaned_weather_links", 1)
	h.input.target = 1
	h.decide("CONFLICT", "equal_version_postcondition_failed", 1)
	h.b.historyExec(t, "DELETE FROM weather_station_zones")
	if !h.decide("APPLIED", "", 1).duplicate {
		t.Fatal("equal complete")
	}
	h.input.target = 2
	h.decide("CONFLICT", "version_gap", 1)
}

func stationPolicyRig(t *testing.T) *stationUnclaimRig {
	return newStationUnclaim(t, stationPrimary, stationBoth, stationPrior, strings.Replace(membershipSWTPolicy, membershipSensor, membershipStation, 1), membershipSchedule, membershipOccurrence)
}

func TestSyncStationUnclaimSource(t *testing.T) {
	h := stationPolicyRig(t)
	h.held = nil
	_, err := h.runStation()
	var drift *membershipDrift
	if !errors.As(err, &drift) {
		t.Fatal(err)
	}
	h.check(stationLinks, "2")
	h.check("SELECT count(*) FROM sync_outbox", "0")
	h.held = drift.required
	out := h.decide("APPLIED", "", 2)
	unclaimPending(t, h.cycleRig, out.mutation)
	h.check("SELECT enabled||':'||sync_version FROM irrigation_policies", "0:2")
	h.check("SELECT state||':'||decision_reason FROM irrigation_occurrences", "SKIPPED:source_unclaimed")
	h.check("SELECT count(*) FROM valve_schedules WHERE enabled=1 AND deleted_at IS NULL", "1")
	h.check(stationState, "[9,null]")
}

func TestSyncStationUnclaimOverflow(t *testing.T) {
	h := newStationUnclaim(t, stationPair, stationPrior, "UPDATE weather_station_zone_state SET sync_version=9007199254740991")
	_, err := h.runStation()
	var refusal *scheduleError
	if !errors.As(err, &refusal) || refusal.code != "version_overflow" {
		t.Fatal(err)
	}
	h.check(stationLinks, "1")
	h.check("SELECT count(*) FROM sync_outbox", "0")
}

func TestSyncStationUnclaimRollback(t *testing.T) {
	for _, fault := range []string{
		`CREATE TEMP TRIGGER reverse_order AFTER INSERT ON sync_outbox WHEN NEW.op='DEVICE_UNCLAIMED' BEGIN UPDATE sync_outbox SET rowid=NEW.rowid+1 WHERE op='WEATHER_STATION_ZONES_REPLACED'; END`,
		`CREATE TEMP TRIGGER lose_weather AFTER INSERT ON sync_outbox WHEN NEW.op='WEATHER_STATION_ZONES_REPLACED' BEGIN DELETE FROM sync_outbox WHERE event_uuid=NEW.event_uuid; END`,
		`CREATE TEMP TRIGGER bad_set AFTER INSERT ON sync_outbox WHEN NEW.op='WEATHER_STATION_ZONES_REPLACED' BEGIN UPDATE sync_outbox SET payload_json='{"zone_uuids":["wrong"]}' WHERE event_uuid=NEW.event_uuid; END`,
		`CREATE TEMP TRIGGER lose_unclaim AFTER INSERT ON sync_outbox WHEN NEW.op='DEVICE_UNCLAIMED' BEGIN DELETE FROM sync_outbox WHERE event_uuid=NEW.event_uuid; END`,
		`CREATE TEMP TRIGGER keep_owner BEFORE UPDATE OF user_id ON devices WHEN OLD.name='Station' BEGIN SELECT RAISE(IGNORE); END`,
		`CREATE TEMP TRIGGER keep_link BEFORE DELETE ON weather_station_zones BEGIN SELECT RAISE(IGNORE); END`,
	} {
		h := stationPolicyRig(t)
		h.b.historyExec(t, fault)
		if _, err := h.runStation(); err == nil {
			t.Fatal(fault)
		}
		h.check(stationLinks, "2")
		h.check(stationState, `[8,"prior"]`)
		h.check(stationRow, `[1,1,1,"0016C001F1000001"]`)
		h.check("SELECT enabled FROM irrigation_policies", "1")
		h.check("SELECT state FROM irrigation_occurrences", "PENDING")
		h.check("SELECT count(*) FROM valve_schedule_pushes", "0")
		h.check("SELECT count(*) FROM sync_outbox", "0")
	}
}
