package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

// Synthetic farm and ChirpStack databases for the import checks: the committed
// 0.9 seed with one cleared Gen1 valve, one cleared Gen2 valve and a linked
// installation, and the ChirpStack 4.12.1 columns the checks read.

const (
	importTestGateway      = "0016C001F1000001"
	importTestInstallation = "11111111-2222-4333-8444-555555555555"
	importTestGen1         = "A840410000000001"
	importTestGen2         = "A840410000000002"
	importTestSensor       = "A840410000000003"
	importTestStranger     = "A840410000000009"
	importWaterTestProfile = "00000000-0000-4000-8000-00000000000"
)

func importGen1Clear(eui string) string {
	var b strings.Builder
	for day := range 7 {
		fmt.Fprintf(&b, `INSERT INTO valve_schedule_pushes(push_id,device_eui,purpose,weekday,fport,payload_hex,state,ack_status,queued_at,acked_at)
			VALUES('%s-%d','%s','WEEKDAY_PLAN',%d,%d,'%s','ACKED',0,'2026-12-20 10:00:00','2026-12-20T10:30:00.000Z');`,
			eui, day, eui, day, 14+day, strings.Repeat("FF", 24))
	}
	return b.String()
}

func importGen2Clear(eui string) string {
	return `INSERT INTO valve_schedule_pushes(push_id,device_eui,purpose,fport,payload_hex,state,ack_status,queued_at,acked_at)
		VALUES('` + eui + `-m','` + eui + `','DAYMASK_PLAN',25,'80','ACKED',1,'2026-12-20 10:00:00','2026-12-20T10:30:00.000Z');`
}

func importFarmSQL() string {
	device := func(eui, name, kind string) string {
		return `INSERT INTO devices(deveui,name,type_id,created_at,updated_at) VALUES('` + eui + `','` + name + `','` + kind + `','2026-01-01','2026-01-01');`
	}
	return `INSERT INTO installation_identity(singleton_id,installation_uuid,current_gateway_device_eui,created_at,updated_at)
			VALUES(1,'` + importTestInstallation + `','` + importTestGateway + `','2026-01-01','2026-01-01');
		INSERT INTO sync_link_state(peer_node,linked,server_url,gateway_device_eui,updated_at,installation_uuid)
			VALUES('cloud',1,'https://cloud.example','` + importTestGateway + `','2026-01-01','` + importTestInstallation + `');
		INSERT INTO users(id,username,password_hash,created_at,user_uuid) VALUES(7,'synthetic','synthetic','2026-01-01','0123456789abcdef0123456789abcdef');
		INSERT INTO irrigation_zones(id,name,user_id,zone_uuid) VALUES(5,'Synthetic zone',7,'zone-5');` +
		device(importTestGen1, "Gen1 valve", "STREGA_VALVE") + device(importTestGen2, "Gen2 valve", "STREGA_VALVE") +
		device(importTestSensor, "Sensor", "DRAGINO_LSN50") +
		`INSERT INTO valve_settings(device_eui,strega_generation) VALUES('` + importTestGen2 + `','GEN2');
		INSERT INTO valve_schedules(schedule_uuid,device_eui,kind,weekdays_mask,start_time,duration_minutes,timezone,enabled)
			VALUES('weekly-off','` + importTestGen1 + `','WEEKLY',127,'06:00',20,'UTC',0);
		INSERT INTO irrigation_schedules(id,irrigation_zone_id,trigger_metric,threshold_kpa,enabled) VALUES(3,5,'SWT_AVG',40,0);` +
		importGen1Clear(importTestGen1) + importGen2Clear(importTestGen2)
}

func importChirpStackSQL() string {
	profile := func(n int, name string) string {
		return fmt.Sprintf("INSERT INTO device_profile VALUES('%s%d','%s','EU868',NULL);", importWaterTestProfile, n, name)
	}
	device := func(eui, name string, profile int) string {
		return fmt.Sprintf("INSERT INTO device VALUES(x'%s','%s%d','%s');", eui, importWaterTestProfile, profile, name)
	}
	return `CREATE TABLE device_profile(id text not null primary key, name varchar(100) not null, region varchar(10) not null, region_config_id varchar(100) null);
		CREATE TABLE device(dev_eui blob not null primary key, device_profile_id text not null references device_profile on delete cascade, name varchar(100) not null);
		CREATE TABLE device_queue_item(id text not null primary key, dev_eui blob references device on delete cascade not null, created_at datetime not null, f_port smallint not null);
		CREATE TABLE multicast_group_queue_item(id text not null primary key, created_at datetime not null, gateway_id blob not null, f_port smallint not null);` +
		profile(1, "OSI STREGA Valve") + profile(2, "OSI STREGA Valve Gen2") + profile(3, "OSI Milesight UC512") + profile(4, "OSI LSN50") +
		device(importTestGen1, "Gen1 valve", 1) + device(importTestGen2, "Gen2 valve", 2) + device(importTestSensor, "Sensor", 4) +
		importQueueSQL("sensor-row", importTestSensor)
}

func importQueueSQL(id, eui string) string {
	return "INSERT INTO device_queue_item VALUES('" + id + "',x'" + eui + "','2026-12-20 10:00:00',2);"
}

func importExec(t *testing.T, path, statements string) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(statements); err != nil {
		t.Fatal(err)
	}
}

// importTemplate builds both databases once; every test works on a copy.
var importTemplate = sync.OnceValues(func() (files [2][]byte, err error) {
	dir, err := os.MkdirTemp("", "osi-import-template-")
	if err != nil {
		return files, err
	}
	defer os.RemoveAll(dir)
	seed, err := farmBootRead(farmBootSeedPath, farmBootSeedSHA)
	if err != nil {
		return files, err
	}
	for i, input := range []struct {
		data []byte
		sql  string
	}{{seed, importFarmSQL()}, {nil, importChirpStackSQL()}} {
		path := filepath.Join(dir, fmt.Sprint(i))
		if err := os.WriteFile(path, input.data, 0o600); err != nil {
			return files, err
		}
		db, err := sql.Open("sqlite", "file:"+path)
		if err != nil {
			return files, err
		}
		_, err = db.Exec(input.sql)
		db.Close()
		if err != nil {
			return files, err
		}
		if files[i], err = os.ReadFile(path); err != nil {
			return files, err
		}
	}
	return files, nil
})

func importTemplateFiles(t *testing.T) (farm, chirpstack []byte) {
	t.Helper()
	files, err := importTemplate()
	if err != nil {
		t.Fatal(err)
	}
	return files[0], files[1]
}

// waterRig runs the check on both databases inside transactions that are
// rolled back, so the cases do not see each other.
type waterRig struct{ farm, chirpstack *sql.DB }

func newWaterRig(t *testing.T) waterRig {
	t.Helper()
	farm, chirpstack := importTemplateFiles(t)
	dir := t.TempDir()
	open := func(name string, data []byte) *sql.DB {
		path := filepath.Join(dir, name)
		writeFixture(t, path, data)
		db, err := sql.Open("sqlite", "file:"+path)
		if err != nil {
			t.Fatal(err)
		}
		db.SetMaxOpenConns(1)
		t.Cleanup(func() { db.Close() })
		return db
	}
	return waterRig{open("farming.db", farm), open("chirpstack.sqlite", chirpstack)}
}

func (r waterRig) check(t *testing.T, farmSQL, chirpstackSQL string, exceptions []importValveException, ids ...string) unsafeWateringReport {
	t.Helper()
	ctx := context.Background()
	begin := func(db *sql.DB, statements string) *sql.Tx {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(statements); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		return tx
	}
	farm := begin(r.farm, farmSQL)
	defer farm.Rollback()
	chirpstack := begin(r.chirpstack, chirpstackSQL)
	defer chirpstack.Rollback()
	report, err := checkUnsafeWatering(ctx, farm, chirpstack, exceptions, ids...)
	if err != nil {
		t.Fatal(err)
	}
	return report
}

func importShut(eui string) importValveException {
	return importValveException{DeviceEUI: eui, Kind: importWaterShut, RecordedBy: "Operator", ApprovedBy: "Approver", RecordedAt: "2026-12-20T10:00:00Z"}
}

func TestUnsafeWaterCleanControl(t *testing.T) {
	rig := newWaterRig(t)
	r := rig.check(t, "", "", nil)
	if err := r.refusal(); err != nil || len(r.Reasons) != 0 {
		t.Fatalf("a cleared farm was refused: %v", r.Reasons)
	}
	if len(r.Schedules) != 2 || r.Schedules[0].Kind != "weekly" || r.Schedules[0].Enabled || r.Schedules[1].Kind != "trigger" || r.Schedules[1].ZoneName != "Synthetic zone" {
		t.Fatalf("schedules = %+v, want the two disabled entries", r.Schedules)
	}
	if len(r.Valves) != 2 || r.Valves[0].Status != "cleared" || r.Valves[1].Status != "cleared" || !r.Valves[0].InFarm || !r.Valves[0].InChirpStack {
		t.Fatalf("valves = %+v", r.Valves)
	}
	if len(r.QueuedDownlinks) != 0 {
		t.Fatal("a sensor's queue row was listed as a valve downlink")
	}
	encoded, err := json.Marshal(r)
	if err != nil || strings.Contains(string(encoded), "null") {
		t.Fatalf("the report has a null list: %s %v", encoded, err)
	}
	// The same state through plain pools, and without a ChirpStack database.
	for _, chirpstack := range []importQuerier{rig.chirpstack, nil, (*sql.DB)(nil)} {
		if r, err := checkUnsafeWatering(context.Background(), rig.farm, chirpstack, nil); err != nil || r.refusal() != nil {
			t.Fatalf("report %v, error %v", r.Reasons, err)
		}
	}
}

// Row 5 of the proof matrix: one unsafe state at a time, the rest clean.
func TestUnsafeWaterPending(t *testing.T) {
	rig := newWaterRig(t)
	expectation := func(state string) string {
		return `INSERT INTO valve_actuation_expectations(expectation_id,device_eui,command_id,commanded_at,commanded_duration_seconds,expected_close_at,volume_source,reconciliation_state,created_at)
			VALUES('e1','` + importTestGen1 + `','c1','2026-12-20',60,'2026-12-20','none','` + state + `','2026-12-20');`
	}
	occurrence := func(state, command string) string {
		return `INSERT INTO irrigation_occurrences(schedule_uuid,local_date,local_time,device_eui,due_at,command_id,state)
			VALUES('s1','2026-12-20','06:00','` + importTestGen1 + `','2026-12-20',` + command + `,'` + state + `');`
	}
	once := func(state string) string {
		return `INSERT INTO valve_once_dispatch_intents(schedule_uuid,device_eui,command_id,state) VALUES('o1','` + importTestGen1 + `','c1','` + state + `');`
	}
	policy := `INSERT INTO irrigation_policies(policy_uuid,zone_uuid,condition_json,timezone,enabled) VALUES('p1','zone-5','{}','UTC',1);`
	onceSchedule := func(state string, enabled int) string {
		return fmt.Sprintf(`INSERT INTO valve_schedules(schedule_uuid,device_eui,kind,fire_at,duration_minutes,timezone,enabled,once_state)
			VALUES('once','%s','ONCE','2026-12-20T10:00:00Z',20,'UTC',%d,'%s');`, importTestGen1, enabled, state)
	}
	type waterCase struct {
		name, farm, chirpstack string
		safe                   bool
	}
	cases := []waterCase{
		{name: "queued valve frame", chirpstack: importQueueSQL("q", importTestGen1)},
		{name: "queued frame of a valve whose profile was renamed", chirpstack: "UPDATE device_profile SET name='Renamed';" + importQueueSQL("q", importTestGen1)},
		{name: "SENT without a command id", farm: occurrence("SENT", "NULL")},
		{name: "SENT without an expectation", farm: occurrence("SENT", "'c1'")},
		{name: "SENT with an expectation that saw no close", farm: occurrence("SENT", "'c1'") + expectation("OBSERVED_UNKNOWN")},
		{name: "SENT with another command's close", farm: occurrence("SENT", "'c2'") + expectation("OBSERVED_CLOSED") + "UPDATE valve_actuation_expectations SET observed_close_at='2026-12-20';"},
		{name: "SENT with an observed close", farm: occurrence("SENT", "'c1'") + expectation("OBSERVED_CLOSED") + "UPDATE valve_actuation_expectations SET observed_close_at='2026-12-20';", safe: true},
		{name: "queued push", farm: `INSERT INTO valve_schedule_pushes(push_id,device_eui,purpose,fport,payload_hex) VALUES('q','` + importTestGen1 + `','SCHEDULER_STATUS',21,'30');`},
		{name: "snapshot key", farm: `INSERT INTO app_settings(key,value) VALUES('valve_snapshot_pending:` + importTestGen1 + `','{}');`},
		{name: "another settings key", farm: `INSERT INTO app_settings(key,value) VALUES('valve_snapshot_emitted:` + importTestGen1 + `','{}');`, safe: true},
		{name: "enabled weekly schedule", farm: "UPDATE valve_schedules SET enabled=1;"},
		{name: "enabled but deleted weekly schedule", farm: "UPDATE valve_schedules SET enabled=1,deleted_at='2026-12-20';", safe: true},
		{name: "pending one-time open", farm: onceSchedule("PENDING", 1)},
		{name: "pending one-time open that is switched off", farm: onceSchedule("PENDING", 0)},
		{name: "cancelled one-time open", farm: onceSchedule("CANCELLED", 1), safe: true},
		{name: "enabled trigger schedule", farm: "UPDATE irrigation_schedules SET enabled=1;"},
		{name: "enabled trigger schedule marked deleted, which the daily run still reads", farm: "UPDATE irrigation_schedules SET enabled=1,deleted_at='2026-12-20';"},
		{name: "enabled policy", farm: policy},
		{name: "disabled policy", farm: policy + "UPDATE irrigation_policies SET enabled=0;", safe: true},
	}
	for _, state := range []string{"PENDING_OBSERVATION", "OBSERVED_RUNNING"} {
		cases = append(cases, waterCase{name: "expectation " + state, farm: expectation(state)})
	}
	for _, state := range []string{"PENDING", "ATTEMPTED", "UNKNOWN"} {
		cases = append(cases, waterCase{name: "once intent " + state, farm: once(state)})
	}
	for _, state := range []string{"SENT", "SKIPPED"} {
		cases = append(cases, waterCase{name: "once intent " + state, farm: once(state), safe: true})
	}
	for _, state := range []string{"PENDING", "CLAIMED", "RESERVED", "ATTEMPTED", "UNKNOWN"} {
		cases = append(cases, waterCase{name: "occurrence " + state, farm: occurrence(state, "NULL")})
	}
	for _, state := range []string{"SKIPPED", "EXPIRED"} {
		cases = append(cases, waterCase{name: "occurrence " + state, farm: occurrence(state, "NULL"), safe: true})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := rig.check(t, tc.farm, tc.chirpstack, nil)
			if tc.safe {
				if err := r.refusal(); err != nil {
					t.Fatalf("refused with %v", r.Reasons)
				}
				return
			}
			if r.refusal() != refuseWaterPending {
				t.Fatalf("reasons = %v, want water_pending first", r.Reasons)
			}
			// An approved exception never excuses pending water.
			r = rig.check(t, tc.farm, tc.chirpstack, []importValveException{importShut(importTestGen1)})
			if r.refusal() != refuseWaterPending {
				t.Fatalf("an exception excused pending water: %v", r.Reasons)
			}
		})
	}
}

func TestUnsafeWaterValves(t *testing.T) {
	rig := newWaterRig(t)
	gen1, gen2 := " WHERE device_eui='"+importTestGen1+"'", " WHERE device_eui='"+importTestGen2+"'"
	stranger := func(profile int) string {
		return fmt.Sprintf("INSERT INTO device VALUES(x'%s','%s%d','Stranger');", importTestStranger, importWaterTestProfile, profile)
	}
	push := func(eui, purpose, weekday, payload, state, ack string) string {
		return `INSERT INTO valve_schedule_pushes(push_id,device_eui,purpose,weekday,fport,payload_hex,state,ack_status,queued_at,acked_at)
			VALUES('newer','` + eui + `','` + purpose + `',` + weekday + `,20,'` + payload + `','` + state + `',` + ack + `,'2026-12-21 10:00:00','2026-12-21T10:30:00.000Z');`
	}
	ff := strings.Repeat("FF", 24)
	cases := []struct {
		name, farm, chirpstack, eui string
		ids                         []string
		safe                        bool
	}{
		{name: "no push history", eui: importTestGen1, farm: "DELETE FROM valve_schedule_pushes" + gen1},
		{name: "one weekday missing", eui: importTestGen1, farm: "DELETE FROM valve_schedule_pushes" + gen1 + " AND weekday=6"},
		{name: "one weekday still holds a program", eui: importTestGen1, farm: "UPDATE valve_schedule_pushes SET payload_hex='FF8600FF8620" + strings.Repeat("FF", 18) + "'" + gen1 + " AND weekday=2"},
		{name: "failed", eui: importTestGen1, farm: "UPDATE valve_schedule_pushes SET state='FAILED',error='negative_ack'" + gen1 + " AND weekday=3"},
		{name: "superseded without a newer clear", eui: importTestGen1, farm: "UPDATE valve_schedule_pushes SET state='SUPERSEDED'" + gen1 + " AND weekday=3"},
		{name: "superseded with a newer clear", eui: importTestGen1, farm: "UPDATE valve_schedule_pushes SET state='SUPERSEDED'" + gen1 + " AND weekday=3;" + push(importTestGen1, "WEEKDAY_PLAN", "3", ff, "ACKED", "0"), safe: true},
		{name: "a newer program after the clear", eui: importTestGen1, farm: push(importTestGen1, "WEEKDAY_PLAN", "3", "00", "ACKED", "0")},
		{name: "wrong Gen1 status", eui: importTestGen1, farm: "UPDATE valve_schedule_pushes SET ack_status=1" + gen1 + " AND weekday=0"},
		{name: "no status", eui: importTestGen1, farm: "UPDATE valve_schedule_pushes SET ack_status=NULL" + gen1 + " AND weekday=0"},
		{name: "answered before it was queued", eui: importTestGen1, farm: "UPDATE valve_schedule_pushes SET acked_at='2026-12-20T09:59:59.999Z'" + gen1 + " AND weekday=0"},
		{name: "answered at the queue time", eui: importTestGen1, farm: "UPDATE valve_schedule_pushes SET acked_at='2026-12-20T10:00:00.000Z'" + gen1 + " AND weekday=0"},
		{name: "answered half a second later", eui: importTestGen1, farm: "UPDATE valve_schedule_pushes SET acked_at='2026-12-20T10:00:00.500Z'" + gen1 + " AND weekday=0", safe: true},
		{name: "no answer time", eui: importTestGen1, farm: "UPDATE valve_schedule_pushes SET acked_at=NULL" + gen1 + " AND weekday=0"},
		{name: "wrong Gen2 status", eui: importTestGen2, farm: "UPDATE valve_schedule_pushes SET ack_status=0" + gen2},
		{name: "a newer Gen2 program after the clear", eui: importTestGen2, farm: push(importTestGen2, "DAYMASK_PLAN", "NULL", "0186008620", "ACKED", "1")},
		{name: "a Gen2 valve with only a Gen1 clear", eui: importTestGen1, farm: "INSERT INTO valve_settings(device_eui,strega_generation) VALUES('" + importTestGen1 + "','GEN2');"},
		{name: "lower-case farm EUI", eui: importTestGen1, farm: "UPDATE valve_schedule_pushes SET device_eui=lower(device_eui),payload_hex='0x'||lower(payload_hex)" + gen1, safe: true},
		{name: "a UC512 in the farm", eui: importTestStranger, farm: "INSERT INTO devices(deveui,name,type_id,created_at,updated_at) VALUES('" + importTestStranger + "','UC512','MILESIGHT_UC512','2026-01-01','2026-01-01');"},
		{name: "a STREGA only ChirpStack knows", eui: importTestStranger, chirpstack: stranger(1)},
		{name: "a STREGA only ChirpStack knows, with clear rows", eui: importTestStranger, chirpstack: stranger(1), farm: importGen1Clear(importTestStranger)},
		{name: "a UC512 only ChirpStack knows", eui: importTestStranger, chirpstack: stranger(3)},
		{name: "a valve on a renamed profile with a saved ID", eui: importTestStranger, chirpstack: "UPDATE device_profile SET name='Renamed';" + stranger(2), ids: []string{importWaterTestProfile + "2"}},
		{name: "a sensor only ChirpStack knows", eui: importTestStranger, chirpstack: stranger(4), ids: []string{importWaterTestProfile + "2"}, safe: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := rig.check(t, tc.farm, tc.chirpstack, nil, tc.ids...)
			if tc.safe {
				if r.refusal() != nil {
					t.Fatalf("reasons = %v, want none", r.Reasons)
				}
				return
			}
			if !slices.Equal(r.Reasons, []importRefusal{refuseValveUncertain}) {
				t.Fatalf("reasons = %v, want valve_uncertain only", r.Reasons)
			}
			if r = rig.check(t, tc.farm, tc.chirpstack, []importValveException{importShut(tc.eui)}, tc.ids...); r.refusal() != nil {
				t.Fatalf("an approved exception did not pass: %v", r.Reasons)
			}
			if !slices.ContainsFunc(r.Valves, func(v importValveStatus) bool { return v.DeviceEUI == tc.eui && v.Status == importWaterShut }) {
				t.Fatalf("valves = %+v", r.Valves)
			}
			if r = rig.check(t, tc.farm, tc.chirpstack, []importValveException{importShut("A8404100000000FF")}, tc.ids...); r.refusal() != refuseValveUncertain {
				t.Fatalf("another valve's exception passed: %v", r.Reasons)
			}
			unapproved := importShut(tc.eui)
			unapproved.ApprovedBy = ""
			if r = rig.check(t, tc.farm, tc.chirpstack, []importValveException{unapproved}, tc.ids...); r.refusal() != refuseExceptionUnapproved {
				t.Fatalf("an unapproved exception gave %v", r.Reasons)
			}
		})
	}
	t.Run("a queued frame for a valve the farm does not know", func(t *testing.T) {
		r := rig.check(t, "", stranger(1)+importQueueSQL("q", importTestStranger), []importValveException{importShut(importTestStranger)})
		if r.refusal() != refuseWaterPending || len(r.QueuedDownlinks) != 1 || r.QueuedDownlinks[0].DeviceEUI != importTestStranger {
			t.Fatalf("reasons %v, downlinks %+v", r.Reasons, r.QueuedDownlinks)
		}
	})
	t.Run("a queued multicast downlink refuses water_pending", func(t *testing.T) {
		r := rig.check(t, "", `INSERT INTO multicast_group_queue_item VALUES('mc-1','2026-12-20 10:00:00',x'0016C001F1000001',10);`, nil)
		if r.refusal() != refuseWaterPending || len(r.QueuedDownlinks) != 1 || r.QueuedDownlinks[0].ID != "mc-1" {
			t.Fatalf("reasons %v, downlinks %+v", r.Reasons, r.QueuedDownlinks)
		}
	})
	t.Run("an unreadable database is an error, never safe", func(t *testing.T) {
		if _, err := checkUnsafeWatering(context.Background(), rig.farm, rig.farm, nil); err == nil {
			t.Fatal("a ChirpStack database without its tables was accepted")
		}
	})
}
