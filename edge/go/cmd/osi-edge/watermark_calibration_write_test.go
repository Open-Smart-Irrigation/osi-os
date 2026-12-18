package main

import (
	"fmt"
	"net/http"
	"osi-edge/internal/jsvalue"
	"strings"
	"testing"
)

const wmLocalPath = "/api/devices/" + membershipSensor + "/watermark/calibration"

func wmWriteRig(t *testing.T) *cycleRig {
	t.Helper()
	h := membershipRig(t, false)
	h.b.watermarkWrites = true
	return h
}
func wmLocalBody(version int) string {
	return fmt.Sprintf(`%s,"expected_sync_version":%d}`, strings.TrimSuffix(wmCalValues, "}"), version)
}
func wmLocalPut(t *testing.T, h *cycleRig, version int) jsvalue.Value {
	t.Helper()
	return h.request(t, "PUT", wmLocalPath, h.admin, wmLocalBody(version), 200)
}

func TestWatermarkWriteRouting(t *testing.T) {
	h := membershipRig(t, false)
	for _, enabled := range []bool{false, true} {
		h.b.watermarkWrites = enabled
		allow := "GET,HEAD"
		if enabled {
			allow += ",PUT,DELETE"
		} else {
			for _, method := range []string{"PUT", "DELETE"} {
				if w := historyPreferenceRequest(h.b, method, wmLocalPath, h.admin, "application/json", wmLocalBody(0)); w.Code != 404 {
					t.Fatalf("%s exposed: %d", method, w.Code)
				}
			}
		}
		if w := historyPreferenceRequest(h.b, "OPTIONS", wmLocalPath, h.admin, "", ""); w.Header().Get("Allow") != allow || w.Code != 200 {
			t.Fatal(w.Header())
		}
		if w := historyPreferenceRequest(h.b, "HEAD", wmLocalPath, h.admin, "", ""); w.Code != 405 {
			t.Fatal(w.Code)
		}
		jwrWant(t, h.request(t, "GET", wmLocalPath, h.admin, "", 200), "0", "sync_version")
	}
	for _, request := range []struct{ method, path, body string }{
		{"PUT", wmLocalPath, wmLocalBody(0)},
		{"DELETE", wmLocalPath + "?expected_sync_version=1", ""},
	} {
		w := historyPreferenceRequest(h.b, request.method, request.path, h.admin, "application/json", request.body)
		headers := w.Header()
		if w.Code != 200 || headers.Get("Access-Control-Allow-Origin") != "*" ||
			headers.Get("Access-Control-Allow-Methods") != "GET,POST,PUT,DELETE,OPTIONS" ||
			headers.Get("Access-Control-Allow-Headers") != "Content-Type,Authorization" {
			t.Fatalf("%s response: %d %v", request.method, w.Code, headers)
		}
	}
}

func TestWatermarkWriteScope(t *testing.T) {
	h := wmWriteRig(t)
	h.request(t, "PUT", wmLocalPath, "", wmLocalBody(0), 401)
	jwrWant(t, h.request(t, "PUT", wmLocalPath, h.collab, wmLocalBody(0), 404), `{"message":"Device not found"}`)
	id := h.create(t)
	h.request(t, "PUT", wmLocalPath, h.collab, wmLocalBody(0), 200)
	h.revoke(t, id)
	h.request(t, "DELETE", wmLocalPath+"?expected_sync_version=1", h.collab, "", 404)
	h.b.historyExec(t, "UPDATE users SET role='viewer' WHERE id=2")
	jwrWant(t, h.request(t, "PUT", wmLocalPath, h.collab, wmLocalBody(1), 403), `{"message":"Forbidden"}`)
	h.check("SELECT sync_version FROM watermark_calibrations", "1")
}

func TestWatermarkWriteUnassigned(t *testing.T) {
	h := wmWriteRig(t)
	h.b.historyExec(t, "UPDATE devices SET irrigation_zone_id=NULL WHERE name='Probe'")
	h.request(t, "PUT", wmLocalPath, h.collab, wmLocalBody(0), 404)
	h.b.historyExec(t, "UPDATE devices SET user_id=2 WHERE name='Probe'")
	h.request(t, "PUT", wmLocalPath, h.collab, wmLocalBody(0), 200)
	h.request(t, "DELETE", wmLocalPath+"?expected_sync_version=1", h.admin, "", 200)
}

func TestWatermarkWriteLegacy(t *testing.T) {
	h := wmWriteRig(t)
	t.Setenv("OSI_SCOPED_ACCESS", "0")
	h.request(t, "PUT", wmLocalPath, "", wmLocalBody(0), 401)
	h.request(t, "PUT", wmLocalPath, h.collab, wmLocalBody(0), 404)
	for _, key := range []string{"bad", membershipStation, "FFFFFFFFFFFFFFFF"} {
		path := strings.Replace(wmLocalPath, membershipSensor, key, 1)
		if key == "bad" {
			jwrWant(t, h.request(t, "PUT", path, h.admin, "{}", 400), `"invalid_deveui"`, "code")
			continue
		}
		jwrWant(t, h.request(t, "PUT", path, h.admin, wmLocalBody(0), 404), `"device_not_found"`, "code")
	}
	wmLocalPut(t, h, 0)
	h.request(t, "DELETE", wmLocalPath+"?expected_sync_version=1", h.collab, "", 404)
}

func TestWatermarkWriteValidation(t *testing.T) {
	h := wmWriteRig(t)
	put := func(body string) jsvalue.Value { return h.request(t, "PUT", wmLocalPath, h.admin, body, 400) }
	jwrWant(t, put("[]"), `"invalid_body"`, "code")
	for field, body := range map[string]string{
		"pullup_1_ohm":       "{}",
		"series_fwd_1_ohm":   strings.Replace(wmCalValues, `"series_fwd_1_ohm":0`, `"series_fwd_1_ohm":501`, 1),
		"measured_at":        strings.Replace(wmCalValues, "2026-05-01", "bad", 1),
		"worst_residual_pct": strings.TrimSuffix(wmCalValues, "}") + `,"worst_residual_pct":101}`,
	} {
		v := put(body)
		jwrWant(t, v, `"invalid_calibration"`, "code")
		jwrWant(t, v, fmt.Sprintf("%q", field), "field")
	}
	for _, body := range []string{wmCalValues, wmLocalBody(-1), strings.TrimSuffix(wmCalValues, "}") + `,"expected_sync_version":true,"dry_run":"true"}`} {
		jwrWant(t, put(body), `"invalid_expected_sync_version"`, "code")
	}
	for _, q := range []string{"", "=1.5", "=1&expected_sync_version=1", "%5B%5D=1"} {
		jwrWant(t, h.request(t, "DELETE", wmLocalPath+"?expected_sync_version"+q, h.admin, "", 400), `"invalid_expected_sync_version"`, "code")
	}
	h.check("SELECT count(*) FROM watermark_calibrations", "0")
}

func TestWatermarkWritePreview(t *testing.T) {
	h := wmWriteRig(t)
	preview := func() jsvalue.Value {
		before := historyPreferenceChangeCount(t, h.b)
		v := h.request(t, "PUT", wmLocalPath, h.admin, strings.TrimSuffix(wmCalValues, "}")+`,"dry_run":true}`, 200)
		if historyPreferenceChangeCount(t, h.b) != before {
			t.Fatal("preview wrote rows")
		}
		jwrWant(t, v, "true", "dry_run")
		return v.Get("preview")
	}
	jwrWant(t, preview(), "null")
	wmWaiting(t, h, 2)
	h.b.historyExec(t, "UPDATE watermark_readings SET payload_hex='00' WHERE id=1")
	v := preview()
	jwrWant(t, v, `"2026-01-01"`, "recorded_at")
	channels := v.Get("channels").List
	if len(channels) != 2 {
		t.Fatal("missing channels")
	}
	for _, ch := range channels {
		jwrWant(t, ch, "100", "fwd_early")
		jwrWant(t, ch, "3995", "rev")
		jwrWant(t, ch, "1001", "r_solved")
		jwrWant(t, ch, "10.4", "kpa")
		jwrWant(t, ch, `"ok"`, "status")
	}
	h.check("SELECT count(*) FROM sync_outbox", "0")
}

func TestWatermarkWriteVersions(t *testing.T) {
	h := wmWriteRig(t)
	del := func(version, status int) jsvalue.Value {
		return h.request(t, "DELETE", fmt.Sprintf("%s?expected_sync_version=%d", wmLocalPath, version), h.admin, "", status)
	}
	jwrWant(t, del(0, 404), `"calibration_not_found"`, "code")
	first := wmLocalPut(t, h, 0)
	jwrWant(t, first, `"2026-05-01T00:00:00.000Z"`, "calibration", "measured_at")
	jwrWant(t, h.request(t, "GET", wmLocalPath, h.admin, "", 200), jwrJSON(t, first, "calibration"), "calibration")
	for _, v := range []jsvalue.Value{del(0, 409), h.request(t, "PUT", wmLocalPath, h.admin, wmLocalBody(0), 409)} {
		jwrWant(t, v, "1", "current_sync_version")
		jwrWant(t, v, `"stale_sync_version"`, "code")
	}
	save := func(tail string) jsvalue.Value {
		return h.request(t, "PUT", wmLocalPath, h.admin, strings.Split(wmCalValues, `,"measured_at"`)[0]+tail, 200)
	}
	jwrWant(t, save(`,"expected_sync_version":"1"}`), `"a840410000000002"`, "calibration", "method")
	jwrWant(t, save(`,"expected_sync_version":2,"method":null,"notes":"prior"}`), "null", "calibration", "method")
	jwrWant(t, del(3, 200), "4", "sync_version")
	del(4, 404)
	jwrWant(t, h.request(t, "GET", wmLocalPath, h.admin, "", 200), "null", "calibration")
	h.check("SELECT count(*) FROM sync_outbox WHERE op='WATERMARK_CALIBRATION_DELETED' AND sync_version=4", "1")
	v := save(`,"expected_sync_version":4}`)
	jwrWant(t, v, "5", "sync_version")
	jwrWant(t, v, "null", "calibration", "notes")
	h.check("SELECT count(*) FROM sync_outbox", "5")
}

func TestWatermarkWriteOutbox(t *testing.T) {
	h := wmWriteRig(t)
	h.b.historyExec(t, "UPDATE sync_link_state SET linked=0")
	wmLocalPut(t, h, 0)
	h.check("SELECT count(*) FROM sync_outbox", "0")
	h.b.historyExec(t, "UPDATE sync_link_state SET linked=1")
	wmLocalPut(t, h, 1)
	jwrWant(t, h.state(), "1", "pendingOutboxCount")
	h.run(cfTransport(func(req *http.Request) (*http.Response, error) {
		events := cycleBody(t, req).Get("events").List
		if len(events) != 1 {
			t.Fatal("expected one calibration")
		}
		jwrWant(t, events[0], "2", "payload", "sync_version")
		jwrWant(t, events[0], `"WATERMARK_CALIBRATION_UPSERTED"`, "op")
		return cycleReply(200, fmt.Sprintf(`{"results":[{"eventUuid":%q,"status":"APPLIED"}]}`, events[0].Get("eventUuid").MustString())), nil
	}))
	jwrWant(t, h.state(), "0", "pendingOutboxCount")
	h.check("SELECT count(*) FROM applied_commands", "0")
}

func TestWatermarkWriteReplay(t *testing.T) {
	h := wmWriteRig(t)
	msg := wmMessage(1, wmSet, 0)
	h.dispatch(msg)
	q := "SELECT binding_hash||intent_hash FROM applied_commands"
	hashes := jwrDB(t, h.b, q)
	if len(hashes) != 128 {
		t.Fatal("missing hashes")
	}
	wmLocalPut(t, h, 1)
	h.dispatch(msg)
	h.check(q, hashes)
	h.check("SELECT sync_version FROM watermark_calibrations", "2")
	h.check("SELECT count(*) FROM sync_outbox", "2")
}

func TestWatermarkWriteRollback(t *testing.T) {
	h := wmWriteRig(t)
	wmWaiting(t, h, 2)
	h.b.historyExec(t, `CREATE TEMP TRIGGER stop_batch BEFORE UPDATE OF ch1_status ON watermark_readings WHEN NEW.id=2 BEGIN SELECT RAISE(ABORT,'fixture'); END`)
	h.request(t, "PUT", wmLocalPath, h.admin, wmLocalBody(0), 500)
	h.check("SELECT count(*) FROM watermark_calibrations", "0")
	h.check("SELECT count(*) FROM sync_outbox", "0")
	h.check("SELECT count(*) FROM watermark_readings WHERE ch1_status='calibration_required'", "2")
	h.check("SELECT count(*) FROM device_data WHERE id=17 AND swt_1 IS NULL", "1")
}

func TestWatermarkWriteResume(t *testing.T) {
	h := wmWriteRig(t)
	wmWaiting(t, h, 502)
	h.b.historyExec(t, `CREATE TEMP TRIGGER stop_batch BEFORE UPDATE OF ch1_status ON watermark_readings WHEN NEW.id=502 BEGIN SELECT RAISE(ABORT,'fixture'); END`)
	v := wmLocalPut(t, h, 0)
	jwrWant(t, v, "true", "backfill_incomplete")
	jwrWant(t, v, "500", "backfilled")
	h.check("SELECT count(*) FROM watermark_readings WHERE calibration_sync_version=1", "500")
	h.check("SELECT count(*) FROM device_data WHERE id=17 AND swt_1=10.4 AND swt_2=42", "1")
	h.check("SELECT count(*) FROM sync_history_dirty_keys WHERE table_name='device_data' AND source_row_id=17 AND change_kind='correction'", "1")
	h.check("SELECT count(*) FROM sync_outbox", "1")
	h.b.historyExec(t, "DROP TRIGGER stop_batch")
	jwrWant(t, wmLocalPut(t, h, 1), "2", "backfilled")
	h.check("SELECT count(*) FROM watermark_readings WHERE calibration_sync_version=2", "2")
}

func TestWatermarkWriteStop(t *testing.T) {
	h := wmWriteRig(t)
	wmWaiting(t, h, 502)
	h.b.historyExec(t, `CREATE TEMP TRIGGER newer AFTER UPDATE OF ch2_status ON watermark_readings WHEN NEW.id=500 BEGIN UPDATE watermark_calibrations SET sync_version=sync_version+1; END`)
	v := wmLocalPut(t, h, 0)
	jwrWant(t, v, "500", "backfilled")
	if v.Get("backfill_incomplete").Kind != jsvalue.Undefined {
		t.Fatal("version stop reported as failure")
	}
	h.check("SELECT sync_version FROM watermark_calibrations", "2")
	h.check("SELECT count(*) FROM watermark_readings WHERE ch1_status='calibration_required'", "2")
}
