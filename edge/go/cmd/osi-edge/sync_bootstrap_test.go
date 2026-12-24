package main

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

const bootstrapOK = `{"success":true}`
const bootstrapPath = "/api/v1/sync/edge/bootstrap"
const bootstrapAt = `"2026-01-02T12:00:00.000Z"`

func (h *cycleRig) bootstrap(tr http.RoundTripper) outboxResult {
	h.t.Helper()
	result, err := h.b.runSyncBootstrap(h.t.Context(), tr, func() time.Time { return h.now }, jsvalue.Value{})
	if err != nil {
		h.t.Fatal(err)
	}
	return result
}

const bootstrapSeed = `UPDATE users SET server_username='remote',server_password_hash='synthetic-password',server_offline_verifier='synthetic-verifier' WHERE id=1;
UPDATE installation_identity SET previous_gateway_device_euis_json='["0016C001F1000001","0016c001f1000002","0016C001F1000002","invalid"]';
INSERT INTO journal_plots(plot_uuid,plot_code,sync_version) VALUES('aaaaaaaa-0000-4000-8000-000000000001','private-plot',3);
INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,created_at,updated_at) VALUES('A840410000000001','sensor','DRAGINO_LSN50',1,1,'a','a'),('A840410000000002','valve','STREGA_VALVE',1,1,'a','a');
INSERT INTO watermark_calibrations(deveui,pullup_1_ohm,pulldown_1_ohm,series_fwd_1_ohm,series_rev_1_ohm,pullup_2_ohm,pulldown_2_ohm,series_fwd_2_ohm,series_rev_2_ohm) VALUES('A840410000000001',40000,40000,10,10,40000,40000,10,10);
INSERT INTO irrigation_schedules(irrigation_zone_id,trigger_metric,threshold_kpa) VALUES(1,'SWT_1',42);
INSERT INTO valve_settings(device_eui) VALUES('A840410000000002');
INSERT INTO valve_schedules(schedule_uuid,device_eui,kind,weekdays_mask,start_time,duration_minutes,timezone,deleted_at) VALUES('cccccccc-0000-4000-8000-000000000001','A840410000000002','WEEKLY',1,'08:00',10,'UTC','2026-01-01 12:00:00');
INSERT INTO valve_actuation_expectations(expectation_id,device_eui,commanded_at,commanded_duration_seconds,expected_close_at,volume_source,created_at,reconciliation_state,transport_json) VALUES('one','A840410000000002','2026-01-01T10:00:00Z',60,'2026-01-01T10:01:00Z','unknown','a','CANCELLED','{}'),('two','A840410000000002','2026-01-01T11:00:00Z',60,'2026-01-01T11:01:00Z','unknown','a','CANCELLED','{"physical_run":{}}');
INSERT INTO irrigation_policies(policy_uuid,zone_uuid,condition_json,timezone) VALUES('bbbbbbbb-0000-4000-8000-000000000001','11111111-1111-4111-8111-111111111111','{"threshold":17}','UTC');
INSERT INTO conditional_irrigation_sync_projections(projection_kind,projection_key,projection_revision,payload_hash,payload_json) SELECT column1,'test',1,lower(hex(zeroblob(32))),json_object('kind',column1) FROM (VALUES ('POLICY_RUNTIME'),('VALVE_RUNTIME'),('DECISION'));
INSERT INTO device_data(deveui,recorded_at,swt_1) VALUES('A840410000000001','2025-12-30T11:59:59.999Z',5),('A840410000000001','2025-12-30T12:00:00.000Z',7),('A840410000000001','2026-01-01T12:00:00.000Z',9);
INSERT INTO dendrometer_readings(deveui,position_um,recorded_at) VALUES('A840410000000001',84,'2025-12-15T12:00:00Z');
INSERT INTO chameleon_readings(deveui,recorded_at) VALUES('A840410000000001','2025-12-15T12:00:00Z');
INSERT INTO dendrometer_daily(deveui,date,computed_at) VALUES('A840410000000001','2025-11-01','a');
INSERT INTO zone_daily_recommendations(zone_id,date,computed_at) VALUES(1,'2025-11-01','a');
INSERT INTO zone_daily_environment(zone_id,date,rain_policy_version,rain_quality_reasons) VALUES(1,'2025-11-01',1,'["gap"]'),(1,'2025-10-01',NULL,'["old"]');
INSERT INTO zone_daily_agronomy(zone_id,date,computed_at) VALUES(1,'2025-12-30','a'),(1,'2025-11-01','a');
INSERT INTO gateway_locations(gateway_device_eui,updated_at) VALUES('0016C001F1000001','a');
INSERT INTO irrigation_events(user_id,irrigation_zone_id,action,payload_json) VALUES(1,1,'event','{"eventUuid":"sample"}');`

func TestSyncBootstrapSnapshot(t *testing.T) {
	h := refreshRig(t)
	t.Setenv("FIRMWARE_VERSION", "")
	t.Setenv("IMAGE_VERSION", "fixture")
	historyRun(t, h.b, bootstrapSeed)
	h.bootstrap(cfTransport(func(req *http.Request) (*http.Response, error) {
		if req.Method != "POST" || req.URL.String() != cfServer+bootstrapPath || req.Header.Get("Authorization") != "Bearer "+cfToken || req.Header.Get("Content-Type") != "application/json" || req.Header.Get("X-OSI-Sync-Protocol") != "" {
			t.Fatal("bootstrap envelope")
		}
		body := cycleBody(t, req)
		text := jwrJSON(t, body)
		for _, secret := range []string{"synthetic-", "private-plot", "password_hash", "server_sync_token", "offline_verifier", "transport_json"} {
			if strings.Contains(text, secret) {
				t.Fatal("unexpected private field")
			}
		}
		if len(body.Fields) != 20 || strings.Index(text, `"devices":`) > strings.Index(text, `"valve_schedules":`) {
			t.Fatal("payload structure")
		}
		for _, key := range []string{"sourceNode", "gatewayDeviceEui"} {
			jwrWant(t, body, `"`+jwrTestGateway+`"`, key)
		}
		identity := body.Get("gatewayIdentity")
		jwrWant(t, identity, `["0016C001F1000002"]`, "previousGatewayDeviceEuis")
		jwrWant(t, identity, `"`+grantAdmin+`"`, "installationUuid")
		jwrWant(t, identity, `"ACTIVE"`, "recoveryState")
		jwrWant(t, identity, `"fixture"`, "edgeBuildVersion")
		jwrWant(t, identity, "1", "journal_manifest", "plots_count")
		sum := sha256.Sum256([]byte("JOURNAL_PLOT\x00" + jwrPlotA + "\x00" + "3"))
		jwrWant(t, identity, fmt.Sprintf(`"%x"`, sum), "journal_manifest", "resource_watermark_hash")
		if !strings.Contains(jwrJSON(t, identity, "syncCapabilities"), "field_journal_v1") {
			t.Fatal("journal capability")
		}
		for key, n := range map[string]int{"users": 2, "devices": 2, "watermark_calibrations": 1, "zones": 1, "schedules": 1, "valve_schedules": 1, "valve_settings": 1, "valve_actuations": 1, "sensorData": 2, "dendroReadings": 1, "chameleonReadings": 1, "dendroDaily": 1, "zoneRecommendations": 1, "zoneEnvironments": 2, "zoneAgronomy": 1, "gatewayLocations": 1, "irrigationEvents": 1} {
			if got := len(body.Get(key).List); got != n {
				t.Fatalf("%s count %d want %d", key, got, n)
			}
		}
		jwrWant(t, body.Get("zones").List[0], `"remote"`, "user", "username")
		jwrWant(t, body.Get("sensorData").List[0], "7", "swt_1")
		jwrWant(t, body.Get("sensorData").List[1], "9", "swt_1")
		jwrWant(t, body.Get("valve_actuations").List[0], `"CANCELLED"`, "status")
		jwrWant(t, body.Get("valve_schedules").List[0], `"2026-01-01T12:00:00.000Z"`, "deleted_at")
		jwrWant(t, body.Get("zoneEnvironments").List[0], `["gap"]`, "rain_quality_reasons")
		jwrWant(t, body.Get("zoneEnvironments").List[1], "null", "rain_quality_reasons")
		jwrWant(t, body.Get("irrigationEvents").List[0], `"sample"`, "event_uuid")
		return cycleReply(200, `{"success":true,"supportedSyncCapabilities":["conditional_irrigation_v1"]}`), nil
	}))
	h.bootstrap(cfTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != bootstrapPath+"/conditional-irrigation-v1" {
			t.Fatal("guarded route")
		}
		body := cycleBody(t, r)
		for _, k := range []string{"irrigationPolicies", "irrigation_policy_runtime", "irrigation_policy_valve_runtime", "irrigation_policy_decisions"} {
			if len(body.Get(k).List) != 1 {
				t.Fatal(k)
			}
		}
		jwrWant(t, body.Get("irrigationPolicies").List[0], "17", "condition", "threshold")
		return cycleReply(503, ""), nil
	}))
	h.bootstrap(cfTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != bootstrapPath || cycleBody(t, r).Get("irrigationPolicies").Kind != jsvalue.Undefined {
			t.Fatal("guard downgrade")
		}
		return cycleReply(200, bootstrapOK), nil
	}))
}

func TestSyncBootstrapCursorAndDelivery(t *testing.T) {
	h := refreshRig(t)
	h.seed("a")
	h.b.historyExec(t, "INSERT INTO sync_cursor(peer_node,last_event_at,last_full_backfill_at) VALUES('cloud','keep','old'),('other','x','y')")
	result := h.bootstrap(cycleAnswer(201, `{"success":true,"token":"synthetic-next","syncTokenExpiresAt":1900000000000}`))
	jwrWant(t, result.patch, bootstrapAt, "lastBootstrapSuccessAt")
	state := h.state()
	jwrWant(t, state, bootstrapAt, "lastBootstrapSuccessAt")
	jwrWant(t, state, `"keep"`, "lastMirroredEventAt")
	jwrWant(t, state, "1", "pendingOutboxCount")
	h.check("SELECT last_full_backfill_at FROM sync_cursor WHERE peer_node='other'", "y")
	h.check("SELECT updated_at||peer_capabilities_json FROM sync_link_state WHERE peer_node='cloud'", "2026-01-02T12:00:00.000Z[]")
	h.check("SELECT updated_at FROM installation_identity", "a")
	h.check("SELECT server_sync_token_expires_at FROM users WHERE id=1", "1900000000000")
	h.run(cfTransport(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Authorization") != "Bearer synthetic-next" || r.URL.Path != cyclePath {
			t.Fatal("bootstrap rotation")
		}
		return cycleReply(200, cycleOne), nil
	}))
	jwrWant(t, h.state(), "0", "pendingOutboxCount")
}

func TestSyncBootstrapStrictMark(t *testing.T) {
	h := refreshRig(t)
	for _, c := range []struct {
		code  int
		reply string
	}{
		{401, bootstrapOK}, {403, bootstrapOK}, {500, bootstrapOK}, {503, bootstrapOK}, {302, bootstrapOK}, {204, ""},
		{200, "{"}, {200, "null"}, {200, "[]"}, {200, `{"success":1}`}, {200, `{"success":"true"}`},
		{200, `{"success":false,"token":"ignored"}`}, {200, `{"applied":1,"rejected":0,"retryable":0}`},
		{200, `{"results":[{"status":"APPLIED"}]}`},
	} {
		patch := h.bootstrap(cycleAnswer(c.code, c.reply)).patch
		jwrWant(t, patch, fmt.Sprint(c.code), "lastError", "statusCode")
		jwrWant(t, patch, `"bootstrap"`, "lastError", "source")
		if patch.Get("updatedAt").Truthy() {
			t.Fatal("false success")
		}
	}
	result := h.bootstrap(cfTransport(func(*http.Request) (*http.Response, error) { return nil, errors.New(cfToken) }))
	jwrWant(t, result.patch, "0", "lastError", "statusCode")
	if strings.Contains(jwrJSON(t, result.patch), cfToken) {
		t.Fatal("transport error exposed credential")
	}
	jwrWant(t, h.state(), "null", "lastBootstrapSuccessAt")
	h.check("SELECT count(*) FROM users WHERE server_sync_token='synthetic-stored-token'", "1")
}

func TestSyncBootstrapRollback(t *testing.T) {
	h := refreshRig(t)
	clock := func() time.Time { return h.now }
	for _, on := range []string{"AFTER INSERT ON sync_cursor", "AFTER UPDATE OF server_sync_token ON users"} {
		h.b.historyExec(t, "CREATE TRIGGER bootstrap_fail "+on+" BEGIN SELECT RAISE(ABORT,'fixture'); END")
		result, err := h.b.runSyncBootstrap(t.Context(), cycleAnswer(200, `{"success":true,"token":"replacement"}`), clock, jsvalue.Value{})
		if err == nil || result.patch.Get("lastBootstrapSuccessAt").Truthy() {
			t.Fatal("failed mark accepted")
		}
		h.check("SELECT count(*) FROM sync_cursor WHERE peer_node='cloud'", "0")
		h.check("SELECT count(*) FROM users WHERE server_sync_token='synthetic-stored-token'", "1")
		h.b.historyExec(t, "DROP TRIGGER bootstrap_fail")
	}
	result, err := h.b.runSyncBootstrap(t.Context(), cycleAnswer(200, bootstrapOK), clock, bootstrapFailure(h.now, 500, "prior"))
	if err != nil {
		t.Fatal(err)
	}
	jwrWant(t, result.patch, "null", "lastError")
	jwrWant(t, h.state(), bootstrapAt, "lastBootstrapSuccessAt")
}

func TestSyncBootstrapGates(t *testing.T) {
	h := refreshRig(t)
	tr := cfTransport(cycleUnexpected)
	h.bootstrap(nil)
	for _, key := range []string{"gatewayMigrationPaused", "gatewayMigrationInProgress", "gatewayMigrationPendingBootstrap"} {
		if _, err := h.b.runSyncBootstrap(t.Context(), tr, func() time.Time { return h.now }, jsvalue.Obj(jsvalue.Property(key, jsvalue.Bool(true)))); err != nil {
			t.Fatal(err)
		}
	}
	for _, key := range []string{"DEVICE_EUI", "DEVICE_EUI_CONFIDENCE", "DEVICE_MQTT_PASSWORD"} {
		old := os.Getenv(key)
		t.Setenv(key, "")
		h.bootstrap(tr)
		t.Setenv(key, old)
	}
	marker := imagePath(statsRestartPath)
	if err := os.MkdirAll(filepath.Dir(marker), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(marker, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	h.bootstrap(tr)
	t.Setenv("OSI_EDGE_DATA_ROOT", t.TempDir())
	historyRun(t, h.b, "UPDATE sync_link_state SET linked=0")
	h.bootstrap(tr)
	historyRun(t, h.b, "UPDATE sync_link_state SET linked=1", "DELETE FROM installation_identity")
	h.bootstrap(tr)
	h.check("SELECT count(*) FROM installation_identity", "0")
	h.check("SELECT count(*) FROM sync_cursor WHERE peer_node='cloud'", "0")
}

func TestSyncBootstrapPeerChange(t *testing.T) {
	for _, q := range []string{"UPDATE sync_link_state SET linked=0", "UPDATE users SET server_sync_token='changed' WHERE id=1", "UPDATE sync_link_state SET peer_capabilities_request_id='changed'", "UPDATE sync_link_state SET cloud_user_id='43'"} {
		h := refreshRig(t)
		result := h.bootstrap(cfTransport(func(*http.Request) (*http.Response, error) {
			h.b.historyExec(t, q)
			return cycleReply(200, `{"success":true,"token":"obsolete"}`), nil
		}))
		jwrWant(t, result.patch, "409", "lastError", "statusCode")
		h.check("SELECT count(*) FROM users WHERE server_sync_token='obsolete'", "0")
		h.check("SELECT count(*) FROM sync_cursor WHERE peer_node='cloud'", "0")
	}
}

// Bootstrap takes no delivery lease: in 0.9 only sync-outbox-build and
// sync-outbox-mark read outboxFlushInFlightAt. A delivery during its request
// marks at once, and bootstrap hands back no follow-up. As in 0.9 the
// delivery captured a newer peer request, so the bootstrap answer is stale
// and the next bootstrap marks. A second bootstrap
// is excluded by the timer's own TryLock (TestCloudTimerOverlap).
func TestSyncBootstrapNoLease(t *testing.T) {
	h := refreshRig(t)
	h.seed("a")
	result := h.bootstrap(cfTransport(func(*http.Request) (*http.Response, error) {
		if h.run(cycleAnswer(200, cycleOne)).followUp {
			t.Fatal("delivery asked for a follow-up")
		}
		if !h.b.writes.TryLock() {
			t.Fatal("writer held during transport")
		}
		h.b.writes.Unlock()
		return cycleReply(200, bootstrapOK), nil
	}))
	if result.followUp {
		t.Fatal("bootstrap handed back a follow-up")
	}
	jwrWant(t, result.patch, `"Bootstrap response context is stale"`, "lastError", "message")
	h.check("SELECT count(*) FROM sync_cursor WHERE peer_node='cloud'", "0")
	jwrWant(t, h.bootstrap(cycleAnswer(200, bootstrapOK)).patch, bootstrapAt, "lastBootstrapSuccessAt")
	h.check("SELECT count(*) FROM sync_outbox WHERE event_uuid='a' AND delivered_at IS NOT NULL", "1")
}

func TestSyncBootstrapInvalidProjection(t *testing.T) {
	h := refreshRig(t)
	h.bootstrap(cycleAnswer(200, `{"success":true,"supportedSyncCapabilities":["conditional_irrigation_v1"]}`))
	h.b.historyExec(t, `INSERT INTO conditional_irrigation_sync_projections(projection_kind,projection_key,projection_revision,payload_hash,payload_json) VALUES('DECISION','bad',1,lower(hex(zeroblob(32))),'[]')`)
	h.now = h.now.Add(time.Hour)
	result, err := h.b.runSyncBootstrap(t.Context(), cfTransport(cycleUnexpected), func() time.Time { return h.now }, jsvalue.Value{})
	if err == nil || result.patch.Get("lastBootstrapSuccessAt").Truthy() {
		t.Fatal("invalid projection accepted")
	}
	jwrWant(t, h.state(), bootstrapAt, "lastBootstrapSuccessAt")
}

func TestSyncBootstrapHistoryLimits(t *testing.T) {
	h := refreshRig(t)
	historyRun(t, h.b,
		`UPDATE journal_catalog_state SET catalog_hash='invalid'`,
		`INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,created_at,updated_at) VALUES('A840410000000001','sensor','DRAGINO_LSN50',1,1,'a','a')`,
		`WITH RECURSIVE samples(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM samples WHERE n<501)
 INSERT INTO device_data(deveui,recorded_at,light_lux) SELECT 'A840410000000001',strftime('%Y-%m-%dT%H:%M:%fZ','2026-01-01','+'||n||' seconds'),n FROM samples`,
		`WITH RECURSIVE events(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM events WHERE n<201)
 INSERT INTO irrigation_events(id,user_id,irrigation_zone_id,action,payload_json) SELECT n,1,1,'sample','{}' FROM events`)
	h.bootstrap(cfTransport(func(r *http.Request) (*http.Response, error) {
		body := cycleBody(t, r)
		identity := body.Get("gatewayIdentity")
		if identity.Get("journal_manifest").Kind != jsvalue.Undefined || strings.Contains(jwrJSON(t, identity), "field_journal_v1") {
			t.Fatal("invalid catalog advertised")
		}
		samples, events := body.Get("sensorData").List, body.Get("irrigationEvents").List
		if len(samples) != 500 || len(events) != 200 {
			t.Fatal("history bounds", len(samples), len(events))
		}
		jwrWant(t, samples[0], "2", "light_lux")
		jwrWant(t, samples[499], "501", "light_lux")
		jwrWant(t, events[0], "201", "event_id")
		jwrWant(t, events[199], "2", "event_id")
		return cycleReply(200, bootstrapOK), nil
	}))
}

// The request body holds occurred_at for every readable created_at, as UTC
// also when the process runs in another zone.
func TestSyncBootstrapEventOccurredAt(t *testing.T) {
	east, local := time.FixedZone("east", 3*3600), time.Local
	t.Cleanup(func() {
		time.Local = local
		jsdate.SetProcessZone(nil)
	})
	cases := []struct{ created, want string }{ // want "" when the field is left out
		{"2026-07-01 23:30:15", "2026-07-01T23:30:15.000Z"},
		{"2026-07-01 23:30:15.25", "2026-07-01T23:30:15.250Z"},
		{"2026-07-01 23:30:15.123456", "2026-07-01T23:30:15.123Z"},
		{" 2026-07-01 23:30:15 ", "2026-07-01T23:30:15.000Z"},
		{"2026-07-01T23:30:15", "2026-07-01T23:30:15.000Z"},
		{"2026-07-01T23:30:15.123Z", "2026-07-01T23:30:15.123Z"},
		{"2026-07-01T23:30:15Z", "2026-07-01T23:30:15.000Z"},
		{"2026-07-02T01:30:15.123+02:00", "2026-07-01T23:30:15.123Z"},
		{"2026-07-01T18:30:15-0500", "2026-07-01T23:30:15.000Z"},
		{"2026-07-02 01:30:15+02:00", "2026-07-01T23:30:15.000Z"},
		{"2026-07-01T23:30:15z", "2026-07-01T23:30:15.000Z"},
		{"2026-07-01 23:30:15.123456789012Z", "2026-07-01T23:30:15.123Z"},
		{"2026-07-01T23:30:15-00:00", "2026-07-01T23:30:15.000Z"},
		{"2026-07-02T23:29:15+23:59", "2026-07-01T23:30:15.000Z"},
		{"2024-02-29 12:00:00", "2024-02-29T12:00:00.000Z"},
		{"9999-12-31T23:59:59Z", "9999-12-31T23:59:59.000Z"},
		{"0000-01-01T00:00:00Z", "0000-01-01T00:00:00.000Z"},
		{"", ""},
		{"unknown", ""},
		{"2025-02-29 12:00:00", ""},
		{"2026-13-01 12:00:00", ""},
		{"2026-07-01 24:00:00", ""},
		{"2026-07-01 23:60:00", ""},
		{"2026-07-01 23:59:60", ""},
		{"2026-07-01T9:00:00Z", ""},
		{"2026-07-01 9:00:00", ""},
		{"2026-7-01T09:00:00Z", ""},
		{"2026-07-01T09:00Z", ""},
		{"2026-07-01T09:00:00.Z", ""},
		{"2026-07-01T09:00:00,5Z", ""},
		{"2026-07-01T12:00:00+01:60", ""},
		{"2026-07-01T12:00:00+0160", ""},
		{"2026-07-01T12:00:00+24:00", ""},
		{"2026-07-01T12:00:00-2400", ""},
		{"2026-07-01T12:00:00+2:00", ""},
		{"2026-07-01T12:00:00+02", ""},
		{"9999-12-31T23:59:59-01:00", ""},
		{"0000-01-01T00:00:00+01:00", ""},
		{"12026-07-01T12:00:00Z", ""},
		{"2026-07-01T12:00:00Zjunk", ""},
		{"2026-07-01 12:00:00 junk", ""},
		{"2026-07-01T12:00:00Z\n2026-07-01T12:00:00Z", ""},
		{"2026-07-01 12:00:00 +02:00", ""},
		{"2026-07-01", ""},
		{"2026-02-30 12:00:00", ""},
		{"1782948615", ""},
	}
	for _, zone := range []*time.Location{time.UTC, east} {
		t.Run(zone.String(), func(t *testing.T) {
			time.Local = zone
			jsdate.SetProcessZone(zone)
			h := refreshRig(t)
			for i, tc := range cases {
				if _, err := h.b.db.ExecContext(t.Context(), "INSERT INTO irrigation_events(id,user_id,irrigation_zone_id,action,created_at) VALUES(?,1,1,'OPEN',?)", i+1, tc.created); err != nil {
					t.Fatal(err)
				}
			}
			historyRun(t, h.b, "INSERT INTO irrigation_events(id,user_id,irrigation_zone_id,action) VALUES(100,1,1,'OPEN')")
			sent := false
			h.bootstrap(cfTransport(func(r *http.Request) (*http.Response, error) {
				sent = true
				events := cycleBody(t, r).Get("irrigationEvents").List
				if len(events) != len(cases)+1 {
					t.Fatal("events", len(events))
				}
				seeded, err := time.Parse("2006-01-02T15:04:05.000Z", events[0].Get("occurred_at").MustString())
				if age := time.Since(seeded); err != nil || age < -time.Minute || age > time.Minute {
					t.Errorf("SQLite default: %s, %v", age, err)
				}
				for i, tc := range cases {
					event := events[len(cases)-i]
					if event.Get("created_at").Kind != jsvalue.Undefined {
						t.Errorf("%q: created_at sent", tc.created)
					}
					got := event.Get("occurred_at")
					if tc.want == "" && got.Kind != jsvalue.Undefined || tc.want != "" && (got.Kind != jsvalue.String || got.MustString() != tc.want) {
						t.Errorf("%q: %s, want %q", tc.created, jwrJSON(t, event), tc.want)
					}
				}
				return cycleReply(200, bootstrapOK), nil
			}))
			if !sent {
				t.Fatal("no bootstrap request")
			}
		})
	}
}
