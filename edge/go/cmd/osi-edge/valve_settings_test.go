package main

import (
	"bytes"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"osi-edge/internal/jsvalue"
)

const (
	editRoot   = "/api/valves/" + membershipValve + "/"
	editID     = "55555555-5555-4555-8555-555555555555"
	editPath   = "schedules/" + editID
	editWeekly = "INSERT INTO valve_schedules(schedule_uuid,device_eui,kind,weekdays_mask,start_time,duration_minutes,timezone,label) VALUES('" + editID + "','" + membershipValve + "','WEEKLY',1,'06:00',20,'UTC','Sun')"
	editOnce   = "INSERT INTO valve_schedules(schedule_uuid,device_eui,kind,fire_at,duration_minutes,timezone,once_state) VALUES('" + editID + "','" + membershipValve + "','ONCE','2030-01-01T12:00:00.000Z',20,'UTC','PENDING')"
	editPause  = `{"status":"deactivated"}`
)

type editRig struct {
	b      *backend
	token  string
	log    []string
	frames []planPush
}

func newEditRig(t *testing.T, scoped string, sql ...string) *editRig {
	t.Helper()
	h := &editRig{b: membershipBackend(t, scoped, append(sql, membershipLinked)...), token: historySessionToken(t, 1, "farmer")}
	h.b.recordValve = func(eui, action string, frames []planPush) error {
		if eui != membershipValve {
			t.Fatalf("unexpected valve %q", eui)
		}
		h.log = append(h.log, action)
		h.frames = frames
		return nil
	}
	return h
}
func (h *editRig) call(t *testing.T, method, path, body string, status int) jsvalue.Value {
	t.Helper()
	w := membershipCall(h.b, method, editRoot+path, h.token, body)
	membershipExpect(t, w, status, "")
	v, err := jsvalue.Parse(w.Body.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	return v
}
func (h *editRig) expect(t *testing.T, actions string, count int) {
	t.Helper()
	if strings.Join(h.log, ",") != actions || len(h.frames) != count {
		t.Fatalf("recorded %v, %d frames", h.log, len(h.frames))
	}
	h.log = nil
}
func TestValveSettingsAuthorization(t *testing.T) {
	for _, scoped := range []string{"", "1"} {
		h := newEditRig(t, scoped, editWeekly, `INSERT INTO user_zone_assignments(assignment_uuid,user_uuid,zone_uuid,created_at) VALUES('other-north','other-account','11111111-1111-4111-8111-111111111111','2026-01-01')`)
		for _, tc := range []struct{ method, path, body string }{
			{"PUT", editPath, `{"label":"x"}`}, {"DELETE", editPath, ""}, {"POST", "scheduler-status", editPause}, {"PUT", "settings", `{"flow_rate_lpm":4}`},
		} {
			for _, tok := range []struct {
				token string
				code  int
			}{{"", 401}, {historySessionToken(t, 2, "other"), 403}, {historySessionToken(t, 3, "viewer"), 403}} {
				membershipExpect(t, membershipCall(h.b, tc.method, editRoot+tc.path, tok.token, tc.body), tok.code, "")
			}
		}
		h.expect(t, "", 0)
		membershipRead(t, h.b, "SELECT sync_version FROM valve_schedules", "0")
		membershipRead(t, h.b, "SELECT count(*) FROM sync_outbox", "0")
		membershipRead(t, h.b, "SELECT count(*) FROM valve_settings", "0")
		// Without a recorder the route is still served: a settings write
		// without a generation change sends nothing.
		h.b.recordValve = nil
		membershipExpect(t, membershipCall(h.b, "PUT", editRoot+"settings", h.token, "{}"), 200, "")
	}
}
func TestValveSettingsWeekly(t *testing.T) {
	h := newEditRig(t, "1", editWeekly)
	result := h.call(t, "PUT", editPath, `{"kind":"ONCE","duration_minutes":30,"label":"Morning"}`, 200)
	if result.Get("pushes_queued").Num != 8 {
		t.Fatal(valveJSON(result))
	}
	h.expect(t, "plan_push,snapshot", 8)
	if h.frames[0].port != 21 || string(h.frames[0].data) != "0" || h.frames[1].port != 14 || !bytes.Equal(h.frames[1].data[:6], []byte{255, 0x86, 0, 255, 6, 0x30}) {
		t.Fatal(h.frames)
	}
	rows := h.call(t, "GET", "schedules", "", 200).Get("schedules").List
	if len(rows) != 1 || rows[0].Get("kind").MustString() != "WEEKLY" || rows[0].Get("label").MustString() != "Morning" {
		t.Fatal(rows)
	}
	membershipRead(t, h.b, "SELECT count(*) FROM sync_outbox WHERE op='VALVE_SCHEDULE_UPSERTED' AND sync_version=1 AND json_extract(payload_json,'$.duration_minutes')=30", "1")
	h.call(t, "DELETE", editPath, "", 200)
	h.expect(t, "plan_push,snapshot", 8)
	for _, f := range h.frames[1:] {
		if !bytes.Equal(f.data, bytes.Repeat([]byte{255}, 24)) {
			t.Fatal(f)
		}
	}
	membershipRead(t, h.b, "SELECT count(*) FROM valve_schedules WHERE deleted_at IS NOT NULL AND sync_version=2", "1")
	membershipRead(t, h.b, "SELECT count(*) FROM sync_outbox WHERE aggregate_type='VALVE_SCHEDULE' AND sync_version=2 AND json_extract(payload_json,'$.deleted_at') IS NOT NULL", "1")
	membershipRead(t, h.b, "SELECT count(*) FROM valve_schedule_pushes WHERE state='SUPERSEDED'", "8")
	if len(h.call(t, "GET", "schedules", "", 200).Get("schedules").List) != 0 {
		t.Fatal("tombstone visible")
	}
	h.call(t, "DELETE", editPath, "", 404)
}
func TestValveSettingsOnce(t *testing.T) {
	h := newEditRig(t, "", editOnce)
	h.call(t, "PUT", editPath, `{"duration_minutes":256}`, 422)
	h.call(t, "PUT", editPath, `{"duration_minutes":"8"}`, 200)
	h.b.historyExec(t, "UPDATE valve_schedules SET once_state='FIRED'")
	if got := h.call(t, "PUT", editPath, `{"fire_at":"2030-01-02T00:00:00Z"}`, 409); got.Get("error").MustString() != "once_fire_at_immutable" {
		t.Fatal(got)
	}
	membershipRead(t, h.b, "SELECT duration_minutes FROM valve_schedules WHERE sync_version=1", "8")
	h.call(t, "DELETE", editPath, "", 200)
	h.expect(t, "", 0)
	membershipRead(t, h.b, "SELECT count(*) FROM valve_schedule_pushes", "0")
}
func TestValveSettingsValidation(t *testing.T) {
	h := newEditRig(t, "", editWeekly, strings.NewReplacer(editID, membershipSouth, "06:00", "07:00", "Sun", "Second").Replace(editWeekly))
	for _, body := range []string{`{"strega_generation":"gen1"}`, `{"flow_rate_lpm":0}`, `{"flow_rate_lpm":"Infinity"}`, `{"default_open_minutes":2.5}`, `{"default_open_minutes":256}`} {
		h.call(t, "PUT", "settings", body, 422)
	}
	h.call(t, "POST", "scheduler-status", `{"status":"ACTIVE "}`, 422)
	h.call(t, "PUT", editPath, `{"weekdays_mask":0}`, 422)
	h.call(t, "PUT", editPath, `{"start_time":"25:00"}`, 422)
	v := h.call(t, "PUT", editPath, `{"duration_minutes":90}`, 422)
	if v.Get("error").MustString() != "plan_conflict" || !strings.Contains(valveJSON(v.Get("details")), "Second") {
		t.Fatal(v)
	}
	h.call(t, "PUT", "schedules/bad", "{}", 404)
	h.call(t, "PUT", "schedules/aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa", "{}", 404)
	h.expect(t, "", 0)
	membershipRead(t, h.b, "SELECT count(*) FROM sync_outbox", "0")
}
func TestValveSettingsGeneration(t *testing.T) {
	h := newEditRig(t, "1", editWeekly)
	v := h.call(t, "PUT", "settings", `{"flow_rate_lpm":"12.5","flow_rate_source":"measured","default_open_minutes":255,"scheduler_status":"DEACTIVATED"}`, 200).Get("settings")
	if v.Get("flow_rate_lpm").Num != 12.5 || v.Get("flow_rate_source").MustString() != "measured" || !v.Get("flow_rate_updated_at").Truthy() || v.Get("scheduler_status").MustString() != "ACTIVE" {
		t.Fatal(v)
	}
	h.expect(t, "", 0)
	membershipRead(t, h.b, "SELECT count(*) FROM sync_outbox WHERE op='VALVE_SETTINGS_UPSERTED'", "2")
	h.call(t, "PUT", "settings", `{"strega_generation":"GEN2","flow_rate_lpm":null}`, 200)
	h.expect(t, "plan_push,snapshot", 3)
	if h.frames[1].port != 25 || !bytes.Equal(h.frames[1].data, []byte{1, 0x86, 0, 6, 0x20}) || !bytes.Equal(h.frames[2].data, []byte{126}) {
		t.Fatal(h.frames)
	}
	h.frames = nil
	h.call(t, "PUT", "settings", `{"strega_generation":"GEN2"}`, 200)
	h.expect(t, "", 0)
	settings := h.call(t, "GET", "schedules", "", 200).Get("settings")
	if settings.Get("flow_rate_source").Kind != jsvalue.Null || settings.Get("flow_rate_updated_at").Kind != jsvalue.Null || settings.Get("default_open_minutes").Num != 255 || settings.Get("strega_generation").MustString() != "GEN2" {
		t.Fatal(settings)
	}
}
func TestValveSettingsStatus(t *testing.T) {
	h := newEditRig(t, "", editWeekly, "UPDATE irrigation_zones SET timezone='Pacific/Kiritimati' WHERE id=11")
	before := time.Now().UTC().Add(14 * time.Hour).Format("2006-01-02")
	h.call(t, "POST", "scheduler-status", `{"status":"skip_today"}`, 202)
	after := time.Now().UTC().Add(14 * time.Hour).Format("2006-01-02")
	h.expect(t, "plan_push,snapshot", 8)
	if string(h.frames[0].data) != "1" {
		t.Fatal(h.frames)
	}
	v := h.call(t, "GET", "schedules", "", 200).Get("settings")
	if day := v.Get("skip_today_date").MustString(); day != before && day != after {
		t.Fatal(day)
	}
	h.call(t, "POST", "scheduler-status", editPause, 202)
	h.expect(t, "plan_push,snapshot", 8)
	if string(h.frames[0].data) != "2" {
		t.Fatal(h.frames)
	}
	membershipRead(t, h.b, "SELECT scheduler_status FROM valve_settings WHERE skip_today_date IS NULL", "DEACTIVATED")
	h.call(t, "POST", "scheduler-status", `{"status":"ACTIVE"}`, 202)
	h.expect(t, "plan_push,snapshot", 8)
	membershipRead(t, h.b, "SELECT count(*) FROM sync_outbox WHERE op='VALVE_SETTINGS_UPSERTED' AND sync_version=3", "1")
}
func TestValveSettingsConditional(t *testing.T) {
	h := newEditRig(t, "1", membershipSWTPolicy, strings.Replace(membershipSchedule, "'conditional'", "'"+editID+"'", 1))
	h.call(t, "PUT", editPath, `{"label":"revised"}`, 200)
	h.expect(t, "conditional_clear,clear", 7)
	h.call(t, "POST", "scheduler-status", `{"status":"ACTIVE"}`, 409)
	h.call(t, "POST", "scheduler-status", editPause, 202)
	h.expect(t, "status", 1)
	if string(h.frames[0].data) != "2" {
		t.Fatal(h.frames)
	}
	membershipRead(t, h.b, "SELECT count(*) FROM valve_schedule_pushes WHERE state='QUEUED' AND purpose='WEEKDAY_PLAN'", "7")
	h.b.historyExec(t, `UPDATE valve_settings SET conditional_control_json=json_set(conditional_control_json,'$.readiness.state','READY')`)
	h.call(t, "POST", "scheduler-status", `{"status":"ACTIVE"}`, 202)
	h.expect(t, "status", 1)
}
func TestValveSettingsMixedMode(t *testing.T) {
	h := newEditRig(t, "", membershipSWTPolicy, membershipSchedule, editWeekly)
	h.call(t, "POST", "scheduler-status", `{"status":"ACTIVE"}`, 409)
	h.call(t, "POST", "scheduler-status", editPause, 202)
	h.expect(t, "status", 1)
	h.call(t, "PUT", editPath, `{"label":"rollback"}`, 409)
	membershipRead(t, h.b, "SELECT label FROM valve_schedules WHERE schedule_uuid='"+editID+"'", "Sun")
}
func TestValveSettingsRollback(t *testing.T) {
	h := newEditRig(t, "", editWeekly)
	h.b.historyExec(t, "CREATE TRIGGER refuse_edit BEFORE INSERT ON sync_outbox BEGIN SELECT RAISE(ABORT,'forced'); END")
	h.call(t, "PUT", editPath, `{"label":"rollback"}`, 500)
	h.call(t, "DELETE", editPath, "", 500)
	h.call(t, "PUT", "settings", `{"flow_rate_lpm":6}`, 500)
	h.expect(t, "", 0)
	membershipRead(t, h.b, "SELECT label FROM valve_schedules WHERE deleted_at IS NULL AND sync_version=0", "Sun")
	h.b.historyExec(t, "DROP TRIGGER refuse_edit")
	h.b.historyExec(t, "CREATE TRIGGER refuse_frame BEFORE INSERT ON valve_schedule_pushes WHEN NEW.fport=14 BEGIN SELECT RAISE(ABORT,'forced'); END")
	h.call(t, "POST", "scheduler-status", editPause, 500)
	h.expect(t, "plan_push", 0)
	for _, table := range []string{"valve_settings", "valve_schedule_pushes", "sync_outbox"} {
		membershipRead(t, h.b, fmt.Sprintf("SELECT count(*) FROM %s", table), "0")
	}
	// A scheduled edit commits before compilation in api.js.
	h.call(t, "PUT", editPath, `{"label":"committed"}`, 500)
	h.expect(t, "plan_push", 0)
	membershipRead(t, h.b, "SELECT label FROM valve_schedules WHERE sync_version=1", "committed")
}

func TestValveSettingsFreshDelete(t *testing.T) {
	for _, weekly := range []bool{true, false} {
		initial, next := editOnce, editWeekly
		if !weekly {
			initial, next = next, initial
		}
		h := newEditRig(t, "", initial)
		unlock := sync.OnceFunc(mustLockValve(t, &h.b.valves, membershipValve))
		defer unlock()
		tail := writerTail(&h.b.valves, membershipValve)
		done := make(chan *httptest.ResponseRecorder, 1)
		go func() { done <- membershipCall(h.b, "DELETE", editRoot+editPath, h.token, "") }()
		waitWriterTail(t, &h.b.valves, membershipValve, tail)
		// Model replacement of a tombstone under the same ID while DELETE waits.
		h.b.historyExec(t, "DELETE FROM valve_schedules")
		h.b.historyExec(t, next)
		unlock()
		membershipExpect(t, awaitWriter(t, done), 200, "")
		if weekly {
			h.expect(t, "plan_push,snapshot", 8)
		} else {
			h.expect(t, "", 0)
		}
	}
}

func TestValveSettingsGuards(t *testing.T) {
	h := newEditRig(t, "1", editWeekly)
	other := historySessionToken(t, 2, "other")
	membershipExpect(t, membershipCall(h.b, "PUT", editRoot+"settings", other, "{}"), 404, "")
	membershipExpect(t, membershipCall(h.b, "PUT", "/api/valves/"+membershipSensor+"/settings", h.token, "{}"), 409, "")
	h.call(t, "PUT", "settings", strings.Repeat(" ", 256*1024)+"{}", 413)
	h.b.historyExec(t, "UPDATE devices SET user_id=3 WHERE deveui='"+membershipValve+"'")
	membershipExpect(t, membershipCall(h.b, "PUT", editRoot+"settings", historySessionToken(t, 3, "viewer"), "{}"), 403, "")
	h.b.historyExec(t, "UPDATE devices SET user_id=1 WHERE deveui='"+membershipValve+"'")
	h.b.historyExec(t, "UPDATE valve_schedules SET device_eui='"+membershipSensor+"'")
	h.call(t, "PUT", editPath, "{}", 404)
	h.call(t, "DELETE", editPath, "", 404)
	h.expect(t, "", 0)
	// The stock catalog serves the routes and their OPTIONS without a recorder.
	h.b.recordValve = nil
	for _, tc := range []struct{ path, methods string }{{editPath, "PUT,DELETE"}, {"scheduler-status", "POST"}, {"settings", "PUT"}} {
		w := membershipCall(h.b, "OPTIONS", editRoot+tc.path, h.token, "")
		membershipExpect(t, w, 200, "")
		for _, m := range strings.Split(tc.methods, ",") {
			if !strings.Contains(w.Header().Get("Allow"), m) {
				t.Fatalf("%s Allow %q lacks %s", tc.path, w.Header().Get("Allow"), m)
			}
		}
	}
	h.call(t, "PUT", editPath, "{}", 404)
	membershipExpect(t, membershipCall(h.b, "POST", "/api/irrigation-zones/schedules/disable-all", h.token, ""), 200, "")
}

func TestValveSettingsConflictPause(t *testing.T) {
	h := newEditRig(t, "", editWeekly, strings.Replace(editWeekly, editID, membershipSouth, 1))
	h.call(t, "POST", "scheduler-status", editPause, 202)
	h.expect(t, "plan_push,snapshot", 1)
	if string(h.frames[0].data) != "2" {
		t.Fatal(h.frames)
	}
	membershipRead(t, h.b, "SELECT scheduler_status FROM valve_settings", "DEACTIVATED")
	if _, err := fixedStatusFrames(t.Context(), h.b.db, membershipValve, false, "ACTIVE", false); err == nil {
		t.Fatal("status override bypassed plan conflict")
	}
}

const editPending = `INSERT INTO valve_actuation_expectations(expectation_id,device_eui,zone_id,command_id,commanded_at,commanded_duration_seconds,expected_close_at,volume_source,reconciliation_state,created_at,transport_json)
 VALUES('pending','A840410000000001',11,'open-1','2026-01-02T06:00:00.000Z',480,'2026-01-02T06:08:00.000Z','unknown','PENDING_OBSERVATION','2026-01-02T06:00:00.000Z','{}')`

func TestValveSettingsPendingObservation(t *testing.T) {
	h := newEditRig(t, "", membershipSWTPolicy, strings.Replace(membershipSchedule, "'conditional'", "'"+editID+"'", 1), editPending)
	h.call(t, "PUT", editPath, `{"label":"pending"}`, 200)
	h.expect(t, "", 0)
	membershipRead(t, h.b, `SELECT json_extract(conditional_control_json,'$.readiness.reason') FROM valve_settings`, "active_conflict")
	v := h.call(t, "DELETE", editPath, "", 200)
	if v.Get("conversion_waits_for").MustString() != "open-1" {
		t.Fatal(v)
	}
	h.expect(t, "snapshot", 8)
}

func TestValveSettingsLifecycle(t *testing.T) {
	h := newEditRig(t, "", membershipSWTPolicy, membershipSchedule, membershipOccurrence)
	membershipCleared(t, h.b, membershipCall(h.b, "DELETE", "/api/irrigation-zones/11/devices/"+membershipSensor, h.token, ""))
	h.call(t, "POST", "scheduler-status", `{"status":"ACTIVE"}`, 409)
	h.expect(t, "", 0)
	h.call(t, "PUT", "settings", `{"strega_generation":"GEN2"}`, 200)
	membershipRead(t, h.b, `SELECT json_extract(conditional_control_json,'$.lifecycle_clear.superseded_reason') FROM valve_settings`, "generation_changed")
}

const editClock = `INSERT INTO valve_schedule_pushes(push_id,device_eui,purpose,fport,payload_hex,transport_json)
 VALUES('captured','A840410000000001','CLOCK_SYNC',22,'00','{"phase":"ACCEPTED","queue_id":"clock"}'),('local','A840410000000001','CLOCK_SYNC',22,'00',NULL)`

func TestValveSettingsRecordedFlush(t *testing.T) {
	for _, conditional := range []bool{false, true} {
		fixtures := []string{editWeekly, editClock}
		if conditional {
			fixtures = []string{membershipSWTPolicy, strings.Replace(membershipSchedule, "'conditional'", "'"+editID+"'", 1), editClock}
		}
		h := newEditRig(t, "", fixtures...)
		record := h.b.recordValve
		h.b.recordValve = func(eui, action string, frames []planPush) error {
			if err := record(eui, action, frames); err != nil {
				return err
			}
			if frames == nil {
				return fmt.Errorf("uncertain synthetic flush")
			}
			return nil
		}
		var v jsvalue.Value
		if conditional {
			v = h.call(t, "PUT", editPath, `{"label":"change"}`, 503)
			h.expect(t, "conditional_clear", 0)
			membershipRead(t, h.b, `SELECT json_extract(conditional_control_json,'$.readiness.reason') FROM valve_settings`, "flush_failed")
		} else {
			v = h.call(t, "POST", "scheduler-status", editPause, 503)
			h.expect(t, "plan_push,snapshot", 8)
			membershipRead(t, h.b, "SELECT scheduler_status FROM valve_settings", "DEACTIVATED")
			membershipRead(t, h.b, "SELECT count(*) FROM valve_schedule_pushes WHERE purpose<>'CLOCK_SYNC' AND state='QUEUED'", "8")
		}
		if v.Get("error").MustString() != "transport_uncertain" {
			t.Fatal(v)
		}
		membershipRead(t, h.b, "SELECT state FROM valve_schedule_pushes WHERE push_id='captured'", "SUPERSEDED")
		membershipRead(t, h.b, "SELECT state FROM valve_schedule_pushes WHERE push_id='local'", "QUEUED")
	}
}
