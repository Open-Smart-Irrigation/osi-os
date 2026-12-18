package main

import (
	"net/http/httptest"
	"strings"
	"testing"

	"osi-edge/internal/jsvalue"
)

// Synthetic identities only. Zones 11 (North) and 12 (South) belong to the
// farmer; zone 13 (Theirs) belongs to another account on the same gateway. The
// seed's insert trigger starts every device at sync_version 1.
const (
	membershipGateway = "0016C001F1000001"
	membershipValve   = "A840410000000001"
	membershipSensor  = "A840410000000002"
	membershipStation = "A840410000000003"
	membershipFree    = "A840410000000004"

	membershipSouth = "22222222-2222-4222-8222-222222222222"

	membershipLinked = `INSERT INTO sync_link_state(peer_node,linked,gateway_device_eui,updated_at)
		VALUES('cloud',1,'0016C001F1000001','2026-01-01T00:00:00.000Z')`
	membershipSchedule = `INSERT INTO valve_schedules(schedule_uuid,device_eui,kind,weekdays_mask,start_time,
		duration_minutes,timezone,condition_policy_uuid) VALUES('conditional','A840410000000001','WEEKLY',127,'06:00',
		20,'UTC','33333333-3333-4333-8333-333333333333')`
	membershipOccurrence = `INSERT INTO irrigation_occurrences(schedule_uuid,local_date,local_time,policy_uuid,device_eui,due_at)
		VALUES('conditional','2026-01-02','06:00','33333333-3333-4333-8333-333333333333','A840410000000001',
		'2026-01-02T06:00:00.000Z')`
	membershipSWTPolicy = `INSERT INTO irrigation_policies(policy_uuid,zone_uuid,condition_json,timezone)
		VALUES('33333333-3333-4333-8333-333333333333','11111111-1111-4111-8111-111111111111',
		'{"kind":"SWT","sources":[{"device_eui":"A840410000000002"}]}','UTC')`
	membershipOutsidePair = `INSERT INTO weather_station_zones(deveui,zone_id) VALUES('A840410000000003',13)`
)

func membershipBackend(t *testing.T, scoped string, statements ...string) *backend {
	t.Helper()
	t.Setenv("DEVICE_EUI", membershipGateway)
	fixtures := []string{
		`INSERT INTO users(id,username,password_hash,created_at,role,user_uuid) VALUES
			(2,'other','synthetic-unused','2026-01-01T00:00:00.000Z','researcher','other-account'),
			(3,'viewer','synthetic-unused','2026-01-01T00:00:00.000Z','viewer','viewer-account')`,
		`INSERT INTO irrigation_zones(id,name,user_id,zone_uuid,gateway_device_eui) VALUES
			(11,'North',1,'11111111-1111-4111-8111-111111111111','0016C001F1000001'),
			(12,'South',1,'22222222-2222-4222-8222-222222222222','0016C001F1000001'),
			(13,'Theirs',2,'44444444-4444-4444-8444-444444444444','0016C001F1000001')`,
		`INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,gateway_device_eui,created_at,updated_at) VALUES
			('A840410000000001','Valve','STREGA_VALVE',1,11,'0016C001F1000001','2026-01-01','2026-01-01'),
			('A840410000000002','Probe','DRAGINO_LSN50',1,11,'0016C001F1000001','2026-01-01','2026-01-01'),
			('A840410000000003','Station','SENSECAP_S2120',1,11,'0016C001F1000001','2026-01-01','2026-01-01'),
			('A840410000000004','Spare','KIWI_SENSOR',1,NULL,'0016C001F1000001','2026-01-01','2026-01-01'),
			('A840410000000005','Theirs','KIWI_SENSOR',2,13,'0016C001F1000001','2026-01-01','2026-01-01')`,
		`INSERT INTO user_zone_assignments(assignment_uuid,user_uuid,zone_uuid,created_at)
			VALUES('viewer-north','viewer-account','11111111-1111-4111-8111-111111111111','2026-01-01')`,
		`INSERT INTO weather_station_zones(deveui,zone_id) VALUES('A840410000000003',11),('A840410000000003',12)`,
		// The insert trigger advances the version to 1.
		`INSERT INTO weather_station_zone_state(deveui,sync_version) VALUES('A840410000000003',0)`,
	}
	return newHistoryWorkspacesBackend(t, scoped, append(fixtures, statements...)...)
}

func membershipCall(b *backend, method, target, authorization, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, target, strings.NewReader(body))
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	if authorization != "" {
		r.Header.Set("Authorization", authorization)
	}
	w := httptest.NewRecorder()
	b.ServeHTTP(w, r)
	return w
}

// membershipExpect checks the status and, unless reply is empty, the body.
func membershipExpect(t *testing.T, w *httptest.ResponseRecorder, status int, reply string) {
	t.Helper()
	if w.Code != status || (reply != "" && w.Body.String() != reply) {
		t.Fatalf("response = %d %s, want %d %s", w.Code, w.Body.String(), status, reply)
	}
}

func membershipRead(t *testing.T, b *backend, query string, want string) {
	t.Helper()
	var value storedValue
	if err := b.db.QueryRow(query).Scan(&value); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	if got := value.jsString(); got != want {
		t.Fatalf("%s = %q, want %q", query, got, want)
	}
}

// membershipUnchanged is every row the routes may write, in one string.
func membershipUnchanged(t *testing.T, b *backend) string {
	t.Helper()
	var value storedValue
	err := b.db.QueryRow(`SELECT
		(SELECT group_concat(deveui||':'||COALESCE(irrigation_zone_id,'-')||':'||sync_version) FROM devices)||'|'||
		COALESCE((SELECT group_concat(deveui||':'||zone_id) FROM weather_station_zones),'')||'|'||
		(SELECT group_concat(sync_version) FROM weather_station_zone_state)||'|'||
		(SELECT COUNT(*) FROM sync_outbox)||'|'||
		(SELECT COUNT(*) FROM valve_settings)||'|'||
		(SELECT COUNT(*) FROM valve_schedule_pushes)||'|'||
		COALESCE((SELECT group_concat(enabled||':'||sync_version) FROM irrigation_policies),'')||'|'||
		COALESCE((SELECT group_concat(state) FROM irrigation_occurrences),'')`).Scan(&value)
	if err != nil {
		t.Fatal(err)
	}
	return value.jsString()
}

func TestZoneMembershipAuthorization(t *testing.T) {
	const assigned = `{"message":"Device is already assigned to a zone","current_zone_id":13,"current_zone_name":"Theirs","current_zone_deleted":false}`
	for _, test := range []struct {
		name, scoped, user, method, path, body string
		status                                 int
		reply                                  string
	}{
		{"legacy missing token", "", "", "PUT", "/api/irrigation-zones/11/devices/" + membershipFree, "", 401, ""},
		{"legacy foreign zone", "", "farmer", "PUT", "/api/irrigation-zones/13/devices/" + membershipFree, "", 404,
			`{"message":"Zone not found or access denied"}`},
		{"legacy foreign device assign", "", "farmer", "PUT", "/api/irrigation-zones/11/devices/A840410000000005", "", 404,
			`{"message":"Device not found or access denied"}`},
		{"legacy foreign device unassign", "", "farmer", "DELETE", "/api/irrigation-zones/13/devices/A840410000000005", "", 404,
			`{"message":"device does not exist","reason":"device_not_found"}`},
		{"legacy weather foreign zone", "", "farmer", "PUT", "/api/devices/" + membershipStation + "/zone-assignments",
			`{"zone_ids":[13]}`, 400, `{"error":"One or more zones not found"}`},
		{"scoped missing token", "1", "", "PUT", "/api/irrigation-zones/11/devices/" + membershipFree, "", 401, ""},
		{"scoped foreign zone", "1", "farmer", "PUT", "/api/irrigation-zones/13/devices/" + membershipFree, "", 404,
			`{"message":"Device not found"}`},
		{"scoped occupied foreign device", "1", "farmer", "PUT", "/api/irrigation-zones/11/devices/A840410000000005", "", 409,
			assigned},
		{"scoped foreign device unassign", "1", "farmer", "DELETE", "/api/irrigation-zones/13/devices/A840410000000005", "",
			404, `{"message":"Device not found"}`},
		{"scoped viewer", "1", "viewer", "DELETE", "/api/irrigation-zones/11/devices/" + membershipSensor, "", 403,
			`{"message":"Forbidden"}`},
		{"scoped weather foreign zone", "1", "farmer", "PUT", "/api/devices/" + membershipStation + "/zone-assignments",
			`{"zone_ids":[13]}`, 404, `{"error":"Zone not found"}`},
		{"scoped weather viewer", "1", "viewer", "PUT", "/api/devices/" + membershipStation + "/zone-assignments",
			`{"zone_ids":[11]}`, 403, `{"error":"Forbidden"}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			b := membershipBackend(t, test.scoped, membershipLinked)
			authorization := ""
			switch test.user {
			case "farmer":
				authorization = historySessionToken(t, 1, "farmer")
			case "viewer":
				authorization = historySessionToken(t, 3, "viewer")
			}
			before := membershipUnchanged(t, b)
			membershipExpect(t, membershipCall(b, test.method, test.path, authorization, test.body), test.status, test.reply)
			if after := membershipUnchanged(t, b); after != before {
				t.Fatalf("refused request wrote: %s, was %s", after, before)
			}
		})
	}
}

func TestZoneMembershipValidation(t *testing.T) {
	const zones = "/api/irrigation-zones/"
	weather := "/api/devices/" + membershipStation + "/zone-assignments"
	for _, test := range []struct {
		name, scoped, method, path, body string
		status                           int
		reply                            string
	}{
		{"zone id is not a number", "", "PUT", zones + "x/devices/" + membershipFree, "", 400, `{"message":"Invalid zone ID"}`},
		{"blank device", "", "PUT", zones + "11/devices/%20", "", 400, `{"message":"Device EUI is required"}`},
		{"unassign from another zone", "", "DELETE", zones + "12/devices/" + membershipSensor, "", 404,
			`{"message":"device is not assigned to this zone","reason":"device_not_found"}`},
		{"over-long device", "", "DELETE", zones + "11/devices/" + strings.Repeat("A", 65), "", 422,
			`{"message":"device_eui is required","reason":"invalid_device_eui"}`},
		{"scoped fractional zone id", "1", "PUT", zones + "11.5/devices/" + membershipFree, "", 400,
			`{"message":"Invalid assignment request"}`},
		{"zone ids not an array", "", "PUT", weather, `{"zone_ids":11}`, 400, `{"error":"zone_ids must be an array"}`},
		{"fractional zone ids", "", "PUT", weather, `{"zone_ids":[11.5]}`, 400, `{"error":"zone_ids must contain only integers"}`},
		{"duplicate zone ids", "", "PUT", weather, `{"zone_ids":[11,11]}`, 400, `{"error":"One or more zones not found"}`},
		{"not a weather station", "", "PUT", "/api/devices/" + membershipFree + "/zone-assignments", `{"zone_ids":[11]}`, 404,
			`{"error":"Device not found"}`},
		{"scoped zone ids not an array", "1", "PUT", weather, `{}`, 400, `{"error":"zone_ids must be an array"}`},
		{"scoped fractional zone ids", "1", "PUT", weather, `{"zone_ids":["x"]}`, 400,
			`{"error":"zone_ids must contain only integers"}`},
		{"no trusted gateway", "", "PUT", weather, `{"zone_ids":[11]}`, 500, `{"error":"runtime gateway must be an EUI-64"}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			b := membershipBackend(t, test.scoped)
			if test.name == "no trusted gateway" {
				t.Setenv("DEVICE_EUI", "")
			}
			before := membershipUnchanged(t, b)
			membershipExpect(t, membershipCall(b, test.method, test.path, historySessionToken(t, 1, "farmer"), test.body),
				test.status, test.reply)
			if after := membershipUnchanged(t, b); after != before {
				t.Fatalf("refused request wrote: %s, was %s", after, before)
			}
		})
	}
}

func TestZoneMembershipMoves(t *testing.T) {
	const path = "/api/irrigation-zones/12/devices/" + membershipFree
	const events = `SELECT group_concat(op) FROM (SELECT op FROM sync_outbox WHERE aggregate_key='A840410000000004' ORDER BY rowid)`
	const row = `SELECT COALESCE(irrigation_zone_id,'-')||':'||sync_version||':'||COALESCE(gateway_device_eui,'-')
		FROM devices WHERE deveui='A840410000000004'`
	for _, mode := range []struct{ name, scoped, zoneUUID, gateway, stored string }{
		// The legacy route binds the zone's gateway; the scoped route keeps the stored one.
		{"legacy", "", "", `"0016C001F1000001"`, membershipGateway},
		{"scoped", "1", `"irrigation_zone_uuid":"` + membershipSouth + `",`, "null", "-"},
	} {
		t.Run(mode.name, func(t *testing.T) {
			b := membershipBackend(t, mode.scoped,
				"UPDATE devices SET gateway_device_eui=NULL WHERE deveui='A840410000000004'", membershipLinked)
			authorization := historySessionToken(t, 1, "farmer")
			fields := `"deveui":"A840410000000004","irrigation_zone_id":12,` + mode.zoneUUID +
				`"gateway_device_eui":` + mode.gateway + `,"sync_version":2,"deleted_at":null}`
			assigned := `{"message":"Device assigned to zone successfully",` + fields
			membershipExpect(t, membershipCall(b, "PUT", path, authorization, ""), 200, assigned)
			membershipRead(t, b, row, "12:2:"+mode.stored)
			membershipRead(t, b, events, "DEVICE_ASSIGNED")
			membershipRead(t, b, `SELECT json_extract(payload_json,'$.zone_uuid') FROM sync_outbox
				WHERE aggregate_key='A840410000000004'`, membershipSouth)

			if mode.scoped == "1" {
				membershipExpect(t, membershipCall(b, "PUT", path, authorization, ""), 202,
					`{"message":"Device is already assigned to this zone",`+fields)
			} else {
				membershipExpect(t, membershipCall(b, "PUT", path, authorization, ""), 200, assigned)
			}
			membershipRead(t, b, events, "DEVICE_ASSIGNED")

			membershipExpect(t, membershipCall(b, "DELETE", path, authorization, ""), 200,
				`{"message":"Device removed from zone successfully","deveui":"A840410000000004","irrigation_zone_id":null,`+
					`"gateway_device_eui":`+mode.gateway+`,"sync_version":3,"deleted_at":null,"clear_results":[]}`)
			membershipRead(t, b, row, "-:3:"+mode.stored)
			membershipRead(t, b, events, "DEVICE_ASSIGNED,DEVICE_UNASSIGNED")
		})
	}
}

// membershipCleared checks a 202 whose one pending clear is the valve's stored
// revision, with its pushes queued and nothing else sent.
func membershipCleared(t *testing.T, b *backend, w *httptest.ResponseRecorder) {
	t.Helper()
	membershipExpect(t, w, 202, "")
	body, err := jsvalue.Parse(w.Body.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	// Assignment replies carry no clear list; unassignment replies do.
	if clears := body.Get("clear_results"); clears.Kind == jsvalue.Array {
		if len(clears.List) != 1 || !clears.List[0].Get("pending").Truthy() ||
			clears.List[0].Get("device_eui").MustString() != membershipValve ||
			clears.List[0].Get("reason").MustString() != "transport_unavailable" {
			t.Fatalf("clear_results = %s", w.Body.String())
		}
		membershipRead(t, b, `SELECT json_extract(conditional_control_json,'$.desired_revision') FROM valve_settings`,
			clears.List[0].Get("revision").MustString())
	}
	membershipRead(t, b, `SELECT json_extract(conditional_control_json,'$.mode') FROM valve_settings`, "LIFECYCLE_CLEAR")
	membershipRead(t, b, `SELECT COUNT(*)>0 AND COUNT(*)=SUM(state='QUEUED') FROM valve_schedule_pushes`, "1")
}

func TestZoneMembershipPolicyLifecycle(t *testing.T) {
	const zones = "/api/irrigation-zones/"
	const policy = `SELECT enabled||':'||sync_version FROM irrigation_policies`
	const occurrence = `SELECT state||':'||COALESCE(decision_reason,'-') FROM irrigation_occurrences`
	const schedule = `SELECT enabled||':'||(deleted_at IS NOT NULL)||':'||sync_version FROM valve_schedules
		WHERE schedule_uuid='conditional'`
	setup := func(t *testing.T, statements ...string) (*backend, string) {
		t.Helper()
		fixtures := []string{membershipSWTPolicy, membershipSchedule, membershipOccurrence}
		b := membershipBackend(t, "", append(fixtures, statements...)...)
		return b, historySessionToken(t, 1, "farmer")
	}
	t.Run("removed source pauses and clears", func(t *testing.T) {
		b, authorization := setup(t)
		membershipCleared(t, b, membershipCall(b, "DELETE", zones+"11/devices/"+membershipSensor, authorization, ""))
		membershipRead(t, b, policy, "0:2")
		membershipRead(t, b, occurrence, "SKIPPED:source_removed")
		membershipRead(t, b, schedule, "1:0:0")
	})
	t.Run("moved valve retires its schedule", func(t *testing.T) {
		b, authorization := setup(t)
		membershipCleared(t, b, membershipCall(b, "PUT", zones+"12/devices/"+membershipValve, authorization, ""))
		membershipRead(t, b, policy, "0:2")
		membershipRead(t, b, occurrence, "SKIPPED:device_membership_changed")
		membershipRead(t, b, schedule, "0:1:1")
		membershipRead(t, b, `SELECT json_extract(conditional_control_json,'$.lifecycle_clear.device.irrigation_zone_id')
			FROM valve_settings`, "12")
	})
	t.Run("second move supersedes the stored clear", func(t *testing.T) {
		b, authorization := setup(t)
		membershipCleared(t, b, membershipCall(b, "PUT", zones+"12/devices/"+membershipValve, authorization, ""))
		membershipExpect(t, membershipCall(b, "PUT", zones+"11/devices/"+membershipValve, authorization, ""), 200, "")
		membershipRead(t, b, `SELECT json_extract(conditional_control_json,'$.mode')||':'||
			json_extract(conditional_control_json,'$.lifecycle_clear.state')||':'||
			json_extract(conditional_control_json,'$.lifecycle_clear.superseded_reason') FROM valve_settings`,
			"FIXED:SUPERSEDED:device_membership_changed")
	})
	t.Run("live fixed schedule is not cleared", func(t *testing.T) {
		b, authorization := setup(t, `INSERT INTO valve_schedules(schedule_uuid,device_eui,kind,weekdays_mask,start_time,
			duration_minutes,timezone) VALUES('fixed','A840410000000001','WEEKLY',1,'07:00',10,'UTC')`)
		membershipExpect(t, membershipCall(b, "PUT", zones+"12/devices/"+membershipValve, authorization, ""), 200, "")
		membershipRead(t, b, schedule, "0:1:1")
		membershipRead(t, b, `SELECT COUNT(*) FROM valve_schedules WHERE schedule_uuid='fixed' AND deleted_at IS NULL`, "1")
		membershipRead(t, b, `SELECT COUNT(*) FROM valve_schedule_pushes`, "0")
	})
	t.Run("dendrometer source pauses", func(t *testing.T) {
		b, authorization := setup(t, `UPDATE irrigation_policies SET condition_json='{"kind":"DENDRO"}'`,
			`UPDATE devices SET dendro_enabled=1 WHERE deveui='A840410000000002'`)
		membershipCleared(t, b, membershipCall(b, "DELETE", zones+"11/devices/"+membershipSensor, authorization, ""))
		membershipRead(t, b, policy, "0:2")
	})
	t.Run("unrelated device keeps the policy", func(t *testing.T) {
		b, authorization := setup(t)
		membershipExpect(t, membershipCall(b, "PUT", zones+"11/devices/"+membershipFree, authorization, ""), 200, "")
		membershipRead(t, b, policy, "1:1")
		membershipRead(t, b, occurrence, "PENDING:-")
		membershipRead(t, b, schedule, "1:0:0")
	})
}

func TestZoneMembershipWeather(t *testing.T) {
	weather := "/api/devices/" + membershipStation + "/zone-assignments"
	station := func(zone string) string { return "/api/irrigation-zones/" + zone + "/devices/" + membershipStation }
	removed := func(zone, version string) string {
		return `{"message":"Device removed from zone successfully","deveui":"A840410000000003","irrigation_zone_id":` + zone +
			`,"gateway_device_eui":"0016C001F1000001","sync_version":` + version + `,"deleted_at":null,"clear_results":[]}`
	}
	const outside = `{"zone_ids":[12,13],"zone_names":["South","Theirs"]}`
	for _, test := range []struct {
		name, scoped, extra, method, path, body string
		status                                  int
		reply, pairs, version, events           string
	}{
		{"one zone", "", "", "PUT", weather, `{"zone_ids":[12]}`, 200,
			`{"zone_ids":[12],"zone_names":["South"],"sync_version":2}`, "12", "2", "1"},
		{"zones ordered by uuid", "", "", "PUT", weather, `{"zone_ids":[12,11]}`, 200,
			`{"zone_ids":[11,12],"zone_names":["North","South"],"sync_version":2}`, "11,12", "2", "1"},
		{"no zones", "", "", "PUT", weather, `{"zone_ids":[]}`, 200,
			`{"zone_ids":[],"zone_names":[],"sync_version":2}`, "", "2", "1"},
		{"scoped keeps outside scope", "1", membershipOutsidePair, "PUT", weather, `{"zone_ids":[12]}`, 200, outside,
			"12,13", "2", "1"},
		{"scoped echoes outside scope", "1", membershipOutsidePair, "PUT", weather, `{"zone_ids":[13,12,12]}`, 200, outside,
			"12,13", "2", "1"},
		{"detach secondary pair", "", "", "DELETE", station("12"), "", 200, removed("11", "1"), "11", "2", "1"},
		{"detach primary pair", "", "", "DELETE", station("11"), "", 200, removed("null", "2"), "12", "2", "1"},
		{"scoped detach primary pair", "1", "", "DELETE", station("11"), "", 200, removed("null", "2"), "12", "2", "1"},
		{"detach refuses a foreign station", "", "UPDATE devices SET gateway_device_eui='0016C001F1000002' WHERE deveui='A840410000000003'",
			"DELETE", station("11"), "", 409,
			`{"message":"device_gateway_mismatch: the station belongs to another gateway","reason":"device_gateway_mismatch"}`,
			"11,12", "1", "0"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var statements []string
			if test.extra != "" {
				statements = append(statements, test.extra)
			}
			b := membershipBackend(t, test.scoped, append(statements, membershipLinked)...)
			membershipExpect(t, membershipCall(b, test.method, test.path, historySessionToken(t, 1, "farmer"), test.body),
				test.status, test.reply)
			membershipRead(t, b, `SELECT COALESCE(group_concat(zone_id),'') FROM (SELECT zone_id FROM weather_station_zones
				WHERE deveui='A840410000000003' ORDER BY zone_id)`, test.pairs)
			membershipRead(t, b, `SELECT sync_version FROM weather_station_zone_state`, test.version)
			membershipRead(t, b, `SELECT COUNT(*) FROM sync_outbox WHERE op='WEATHER_STATION_ZONES_REPLACED'`, test.events)
		})
	}
}

func TestZoneMembershipRollback(t *testing.T) {
	const zones = "/api/irrigation-zones/"
	weather := "/api/devices/" + membershipStation + "/zone-assignments"
	abort := func(event string) string {
		return `CREATE TRIGGER synthetic_abort BEFORE INSERT ON ` + event + ` BEGIN SELECT RAISE(ABORT,'synthetic failure'); END`
	}
	for _, test := range []struct {
		name, scoped, fail, method, path, body string
		status                                 int
		reply                                  []string
	}{
		{"outbox failure", "", abort("sync_outbox WHEN NEW.op='DEVICE_UNASSIGNED'"), "DELETE",
			zones + "11/devices/" + membershipSensor, "", 500, []string{"synthetic failure", `"reason":"SQLITE_CONSTRAINT"`}},
		{"clear push failure", "", abort("valve_schedule_pushes"), "PUT", zones + "12/devices/" + membershipValve, "", 500,
			[]string{"synthetic failure"}},
		{"weather pair failure", "", abort("weather_station_zones WHEN NEW.zone_id=12"), "PUT", weather,
			`{"zone_ids":[12]}`, 500, []string{"synthetic failure"}},
		{"scoped weather pair failure", "1", abort("weather_station_zones WHEN NEW.zone_id=12"), "PUT", weather,
			`{"zone_ids":[12]}`, 500, []string{"synthetic failure"}},
		{"account link in progress", "", "UPDATE sync_link_state SET link_attempt_json='{}'", "DELETE",
			zones + "11/devices/" + membershipSensor, "", 409, []string{`"reason":"link_in_progress"`}},
		{"busy valve writer", "", "", "PUT", zones + "12/devices/" + membershipValve, "", 409,
			[]string{`"reason":"valves_busy"`}},
	} {
		t.Run(test.name, func(t *testing.T) {
			statements := []string{membershipSWTPolicy, membershipSchedule, membershipOccurrence, membershipLinked}
			if test.fail != "" {
				statements = append(statements, test.fail)
			}
			b := membershipBackend(t, test.scoped, statements...)
			if test.fail == "" {
				defer mustLockValve(t, &b.valves, membershipValve)()
			}
			before := membershipUnchanged(t, b)
			w := membershipCall(b, test.method, test.path, historySessionToken(t, 1, "farmer"), test.body)
			membershipExpect(t, w, test.status, "")
			for _, part := range test.reply {
				if !strings.Contains(w.Body.String(), part) {
					t.Fatalf("response %s lacks %s", w.Body.String(), part)
				}
			}
			if after := membershipUnchanged(t, b); after != before {
				t.Fatalf("failed request wrote: %s, was %s", after, before)
			}
			membershipRead(t, b, `SELECT COUNT(*) FROM valve_schedules WHERE deleted_at IS NULL`, "1")
		})
	}
}
