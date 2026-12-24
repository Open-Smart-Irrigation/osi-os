package main

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"osi-edge/internal/jsvalue"
)

const crPath = "/api/devices/" + membershipSensor + chameleonRefreshSuffix
const crInsert = `INSERT INTO chameleon_readings(deveui,recorded_at,array_id,r1_ohm_comp) VALUES ('` + membershipSensor + `','2026-01-02','` + cfMissing + `',1000)`

func crRig(t *testing.T) *cycleRig {
	t.Helper()
	h := membershipRig(t, false)
	h.b.chameleonRefresh = &chameleonRefreshAdapter{transport: cfTransport(cycleUnexpected), now: cfClock}
	historyRun(t, h.b, "DELETE FROM chameleon_calibrations", "DELETE FROM chameleon_calibration_misses", crInsert, "DELETE FROM sync_outbox")
	return h
}

func crPost(h *cycleRig, status int) jsvalue.Value {
	h.t.Helper()
	return h.request(h.t, "POST", crPath, h.admin, "", status)
}

func TestChameleonRefreshOptIn(t *testing.T) {
	h := membershipRig(t, false)
	for _, a := range []*chameleonRefreshAdapter{nil, {now: cfClock}, {transport: cfTransport(cycleUnexpected)}} {
		h.b.chameleonRefresh = a
		if w := historyPreferenceRequest(h.b, "POST", crPath, h.admin, "", ""); w.Code != 404 {
			t.Fatal(w.Code)
		}
	}
}

func TestChameleonRefreshScoped(t *testing.T) {
	h := crRig(t)
	h.request(t, "POST", crPath, "", "", 401)
	jwrWant(t, h.request(t, "POST", crPath, h.collab, "", 404), `{"message":"Device not found"}`)
	h.create(t)
	jwrWant(t, h.request(t, "POST", crPath, h.collab, "", 404), `{"error":"no_array_id_seen"}`)
	h.b.historyExec(t, "UPDATE users SET role='viewer' WHERE id=2")
	jwrWant(t, h.request(t, "POST", crPath, h.collab, "", 403), `{"message":"Forbidden"}`)
	// The unassigned soil-owner exception does not apply to manual refresh.
	h.b.historyExec(t, "UPDATE devices SET irrigation_zone_id=NULL WHERE name='Probe'")
	jwrWant(t, crPost(h, 404), `{"message":"Device not found"}`)
}

func TestChameleonRefreshLegacy(t *testing.T) {
	h := crRig(t)
	t.Setenv("OSI_SCOPED_ACCESS", "0")
	h.request(t, "POST", crPath, "", "", 401)
	jwrWant(t, h.request(t, "POST", crPath, h.collab, "", 404), `"no_array_id_seen"`, "error")
	h.b.historyExec(t, "UPDATE devices SET deleted_at='2026-01-03' WHERE name='Probe'")
	jwrWant(t, crPost(h, 404), `"no_array_id_seen"`, "error")
	historyRun(t, h.b, "UPDATE devices SET deleted_at=NULL WHERE name='Probe'", "UPDATE chameleon_readings SET array_id=NULL")
	jwrWant(t, crPost(h, 404), `"no_array_id_seen"`, "error")
}

func TestChameleonRefreshRequest(t *testing.T) {
	h := crRig(t)
	historyRun(t, h.b, `INSERT INTO chameleon_readings(deveui,recorded_at,array_id) VALUES
('`+membershipSensor+`','2026-01-03','ab c/+?'),('`+membershipSensor+`','2026-01-04',NULL)`)
	called := 0
	h.b.chameleonRefresh.transport = cfTransport(func(r *http.Request) (*http.Response, error) {
		called++
		if r.Method != "GET" || r.URL.String() != cfServer+"/api/v1/sync/chameleon/calibrations/AB%20C%2F%2B%3F" || r.Header.Get("Authorization") != "Bearer "+cfToken || r.Body != nil {
			t.Fatal("unexpected lookup request")
		}
		if _, ok := r.Context().Deadline(); !ok {
			t.Fatal("missing deadline")
		}
		if !h.b.writes.TryLock() {
			t.Fatal("writer gate held across HTTP")
		}
		defer h.b.writes.Unlock()
		if h.b.db.Stats().InUse != 0 {
			t.Fatal("DB connection held across HTTP")
		}
		h.check("SELECT count(*) FROM chameleon_readings", "3")
		return cycleReply(503, ""), nil
	})
	jwrWant(t, crPost(h, 200), `"pending"`, "status")
	if called != 1 {
		t.Fatal(called)
	}
}

func TestChameleonRefreshConfig(t *testing.T) {
	h := crRig(t)
	h.b.historyExec(t, "UPDATE users SET server_url=NULL,server_sync_token=NULL")
	jwrWant(t, crPost(h, 503), `{"error":"sync not configured"}`)
	// Only the linked calibration peer is a target: no environment fallback.
	t.Setenv("CLOUD_SERVER_URL", cfServer+"/")
	t.Setenv("SYNC_TOKEN", "synthetic-fallback")
	jwrWant(t, crPost(h, 503), `{"error":"sync not configured"}`)
}

func TestChameleonRefreshFailure(t *testing.T) {
	h := crRig(t)
	before := historyPreferenceChangeCount(t, h.b)
	h.b.chameleonRefresh.transport = cfTransport(func(r *http.Request) (*http.Response, error) {
		return nil, errors.New(r.URL.String() + r.Header.Get("Authorization"))
	})
	jwrWant(t, crPost(h, 502), `{"error":"fetch failed: request failed"}`)
	h.b.chameleonRefresh.transport = cfTransport(cycleUnexpected)
	t.Setenv("DEVICE_MQTT_PASSWORD", "")
	jwrWant(t, crPost(h, 503), `{"error":"sync not configured"}`)
	t.Setenv("DEVICE_MQTT_PASSWORD", "synthetic")
	// An account server that is not the linked one is no peer.
	h.b.historyExec(t, "UPDATE users SET server_url='http://cloud.invalid' WHERE id=1")
	jwrWant(t, crPost(h, 503), `{"error":"sync not configured"}`)
	if historyPreferenceChangeCount(t, h.b) != before+1 {
		t.Fatal("failed request changed local data")
	}
}

func TestChameleonRefreshUpstream(t *testing.T) {
	h := crRig(t)
	before := historyPreferenceChangeCount(t, h.b)
	for _, status := range []int{200, 201, 302, 401, 403, 500} {
		body := cpRow(cfMissing, 3, "")
		if status == 200 {
			body = "malformed"
		}
		h.b.chameleonRefresh.transport = cycleAnswer(status, body)
		jwrWant(t, crPost(h, 200), `{"status":"pending","detail":"upstream unavailable"}`)
	}
	h.b.chameleonRefresh.transport = cycleAnswer(200, `{"array_id":"invalid"}`)
	jwrWant(t, crPost(h, 200), `{"status":"unknown","detail":"invalid array_id"}`)
	if historyPreferenceChangeCount(t, h.b) != before {
		t.Fatal("invalid answer wrote rows")
	}
}

func TestChameleonRefreshMiss(t *testing.T) {
	h := crRig(t)
	calls := 0
	h.b.chameleonRefresh.transport = cfTransport(func(*http.Request) (*http.Response, error) {
		calls++
		return cycleReply(404, cpRow(cfMissing, 1, "")), nil
	})
	for range 2 {
		jwrWant(t, crPost(h, 200), `{"status":"unknown"}`)
	}
	if calls != 2 {
		t.Fatal("manual request suppressed by recent miss")
	}
	h.check("SELECT array_id||':'||last_tried||':'||reason FROM chameleon_calibration_misses", cfMissing+":"+cpAt+":not_found")
	h.check("SELECT count(*) FROM chameleon_readings WHERE calibration_status IS NULL", "1")
	h.check("SELECT count(*) FROM chameleon_calibrations", "0")
	h.check("SELECT count(*) FROM sync_outbox", "0")
}

func TestChameleonRefreshReplace(t *testing.T) {
	h := crRig(t)
	historyRun(t, h.b,
		`INSERT INTO device_data(id,deveui,recorded_at) VALUES(17,'`+membershipSensor+`','2026-01-02')`,
		`INSERT INTO chameleon_readings(deveui,recorded_at,array_id) VALUES
('`+membershipSensor+`','2026-01-01','`+cpThirdArray+`'),('`+membershipSensor+`','2025-12-30','`+cfMissing+`')`,
		"DELETE FROM sync_outbox", "DELETE FROM sync_history_dirty_keys")
	h.b.chameleonRefresh.transport = cycleAnswer(200, cpRow("99887766554433aa", 2, ""))
	jwrWant(t, crPost(h, 200), `{"status":"calibrated","sensor_id":"S-TEST-NEW"}`)
	h.check("SELECT source||':'||fetched_at FROM chameleon_calibrations", "via_api:"+cpAt)
	h.b.chameleonRefresh.transport = cycleAnswer(200, cpRow(cfMissing, 3, `"source":"lab"`))
	jwrWant(t, crPost(h, 200), `{"status":"calibrated","source":"lab","sensor_id":"S-TEST-NEW"}`)
	h.check("SELECT count(*) FROM chameleon_calibrations WHERE array_id='"+cfMissing+"' AND sensor1_b=3 AND source='lab'", "1")
	h.check("SELECT count(*) FROM chameleon_readings WHERE calibration_status='calibrated' AND array_id='"+cfMissing+"'", "2")
	h.check("SELECT count(*) FROM chameleon_readings WHERE calibration_status IS NULL AND array_id='"+cpThirdArray+"'", "1")
	h.check("SELECT count(*) FROM device_data WHERE id=17 AND swt_1 IS NULL", "1")
	h.check("SELECT count(*) FROM sync_history_dirty_keys WHERE table_name='device_data'", "0")
	h.check("SELECT count(*) FROM sync_outbox", "0")
}

func TestChameleonRefreshRollback(t *testing.T) {
	h := crRig(t)
	h.b.chameleonRefresh.transport = cycleAnswer(200, cpRow(cfMissing, 2, ""))
	crPost(h, 200)
	historyRun(t, h.b, "UPDATE chameleon_readings SET calibration_status=NULL",
		`CREATE TEMP TRIGGER stop_refresh BEFORE UPDATE OF calibration_status ON chameleon_readings BEGIN SELECT RAISE(ABORT,'fixture'); END`)
	h.b.chameleonRefresh.transport = cycleAnswer(200, cpRow(cfMissing, 4, ""))
	v := crPost(h, 500)
	if !strings.Contains(v.Get("error").MustString(), "fixture") {
		t.Fatal("wrong failure")
	}
	h.check("SELECT count(*) FROM chameleon_calibrations WHERE sensor1_b=2", "1")
	h.check("SELECT count(*) FROM chameleon_readings WHERE calibration_status IS NULL", "1")
}

// Both the scheduled calibration lookup and the manual refresh select only the
// newest linked account (ORDER BY server_linked_at DESC, id DESC) and never
// fall back to an older linked row or environment variables.
func TestChameleonCalibrationSelectsNewestLinkedAccount(t *testing.T) {
	const (
		oldURL   = "https://older.invalid"
		newURL   = "https://newer.invalid"
		oldToken = "synthetic-older-token"
		newToken = "synthetic-newer-token"
		oldTime  = "2026-01-01T00:00:00.000Z"
		newTime  = "2026-02-01T00:00:00.000Z"
	)
	type acct struct {
		url, token, linkedAt any
	}
	for _, tc := range []struct {
		name      string
		u1, u2    acct
		linkURL   string
		wantURL   string
		wantToken string
	}{
		{
			name: "newest link has higher id",
			u1:   acct{oldURL, oldToken, oldTime}, u2: acct{newURL, newToken, newTime},
			linkURL: newURL, wantURL: newURL, wantToken: newToken,
		},
		{
			name: "newest link has lower id",
			u1:   acct{newURL, newToken, newTime}, u2: acct{oldURL, oldToken, oldTime},
			linkURL: newURL, wantURL: newURL, wantToken: newToken,
		},
		{
			name: "tied link times use higher id",
			u1:   acct{oldURL, oldToken, newTime}, u2: acct{newURL, newToken, newTime},
			linkURL: newURL, wantURL: newURL, wantToken: newToken,
		},
		{
			name: "missing link time sorts last",
			u1:   acct{newURL, newToken, oldTime}, u2: acct{oldURL, oldToken, nil},
			linkURL: newURL, wantURL: newURL, wantToken: newToken,
		},
		{
			name: "newest link has null token",
			u1:   acct{oldURL, oldToken, oldTime}, u2: acct{newURL, nil, newTime},
			linkURL: newURL,
		},
		{
			name: "newest link has null token with link on older server",
			u1:   acct{oldURL, oldToken, oldTime}, u2: acct{newURL, nil, newTime},
			linkURL: oldURL,
		},
		{
			name: "newest link has empty token",
			u1:   acct{oldURL, oldToken, oldTime}, u2: acct{newURL, "", newTime},
			linkURL: newURL,
		},
		{
			name: "newest link has blank token",
			u1:   acct{oldURL, oldToken, oldTime}, u2: acct{newURL, " ", newTime},
			linkURL: newURL,
		},
		{
			name: "newest link has blank address",
			u1:   acct{oldURL, oldToken, oldTime}, u2: acct{" ", newToken, newTime},
			linkURL: oldURL,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := crRig(t)
			t.Setenv("CLOUD_SERVER_URL", "https://env.invalid")
			t.Setenv("CLOUD_SYNC_TOKEN", "synthetic-env-token")
			t.Setenv("SYNC_TOKEN", "synthetic-env-legacy")
			for id, a := range map[int]acct{1: tc.u1, 2: tc.u2} {
				if _, err := h.b.db.Exec(
					`UPDATE users SET auth_mode='server', server_url=?, server_sync_token=?, server_linked_at=?, cloud_user_id='42' WHERE id=?`,
					a.url, a.token, a.linkedAt, id,
				); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := h.b.db.Exec(`UPDATE sync_link_state SET server_url=?, cloud_user_id='42' WHERE peer_node='cloud'`, tc.linkURL); err != nil {
				t.Fatal(err)
			}

			// 1. Scheduled calibration lookup
			var batchSeen []*http.Request
			batchTr := cfTransport(func(r *http.Request) (*http.Response, error) {
				batchSeen = append(batchSeen, r)
				return cycleReply(200, `{}`), nil
			})
			if err := h.b.fetchPeerCalibrations(t.Context(), batchTr, cfClock); err != nil {
				t.Fatal(err)
			}
			if tc.wantURL == "" {
				if len(batchSeen) != 0 {
					t.Fatalf("scheduled lookup sent %d requests, want 0 (%s)", len(batchSeen), batchSeen[0].URL)
				}
			} else {
				if len(batchSeen) != 1 {
					t.Fatalf("scheduled lookup sent %d requests, want 1", len(batchSeen))
				}
				if got, want := batchSeen[0].URL.String(), tc.wantURL+chameleonLookupPath; got != want {
					t.Fatalf("scheduled lookup URL = %q, want %q", got, want)
				}
				if got, want := batchSeen[0].Header.Get("Authorization"), "Bearer "+tc.wantToken; got != want {
					t.Fatalf("scheduled lookup auth = %q, want %q", got, want)
				}
			}

			// 2. Manual calibration refresh
			var manualSeen []*http.Request
			h.b.chameleonRefresh.transport = cfTransport(func(r *http.Request) (*http.Response, error) {
				manualSeen = append(manualSeen, r)
				return cycleReply(200, cpRow(cfMissing, 3, "")), nil
			})
			if tc.wantURL == "" {
				jwrWant(t, crPost(h, 503), `{"error":"sync not configured"}`)
				if len(manualSeen) != 0 {
					t.Fatalf("manual refresh sent %d requests, want 0 (%s)", len(manualSeen), manualSeen[0].URL)
				}
			} else {
				jwrWant(t, crPost(h, 200), `{"status":"calibrated","sensor_id":"S-TEST-NEW"}`)
				if len(manualSeen) != 1 {
					t.Fatalf("manual refresh sent %d requests, want 1", len(manualSeen))
				}
				if got, want := manualSeen[0].URL.String(), tc.wantURL+"/api/v1/sync/chameleon/calibrations/"+cfMissing; got != want {
					t.Fatalf("manual refresh URL = %q, want %q", got, want)
				}
				if got, want := manualSeen[0].Header.Get("Authorization"), "Bearer "+tc.wantToken; got != want {
					t.Fatalf("manual refresh auth = %q, want %q", got, want)
				}
			}
		})
	}
}
