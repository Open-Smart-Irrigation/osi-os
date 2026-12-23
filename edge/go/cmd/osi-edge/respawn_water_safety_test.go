package main

import (
	"bytes"
	"fmt"
	"log"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/chirpstack/chirpstack/api/go/v4/api"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// procd restarts osi-edge without a limit (respawn 3600 5 -1), so a start can
// repeat every few seconds. These tests crash a sender at a named point, reopen
// the same database under a new backend and count what reaches the radio.
//
// A crash is made by the real sender: temporary triggers abort the writes that
// would follow the crash point, so the rows left behind are the ones the sender
// had committed. The triggers belong to the connection and end with it.

const (
	respawnZone = `INSERT INTO irrigation_zones(id,name,user_id,zone_uuid,gateway_device_eui) VALUES(1,'Zone',1,'respawn-zone','` + jwrTestGateway + `')`
	respawnPair = `INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,created_at,updated_at) VALUES
		('` + dispatchDevice + `','Valve','STREGA_VALVE',1,1,'2026-01-01','2026-01-01'),
		('` + respawnProbe + `','Probe','KIWI_SENSOR',1,1,'2026-01-01','2026-01-01')`
	respawnDaily = `INSERT INTO irrigation_schedules(irrigation_zone_id,trigger_metric,threshold_kpa,duration_minutes,enabled,response_mode,sync_version,updated_at)
		VALUES(1,'SWT_1',30,20,1,'fixed',1,'2026-01-01T00:00:00.000Z')`
	respawnProbe  = "A840410000000002"
	respawnOnceID = "ceaa2200-0000-4000-8000-000000000001"

	// The write that records a lost reply does not happen.
	respawnNoReply = `CREATE TEMP TRIGGER respawn_reply BEFORE UPDATE OF transport_json ON valve_actuation_expectations
		WHEN json_extract(NEW.transport_json,'$.phase')='UNKNOWN' BEGIN SELECT RAISE(ABORT,'respawn crash'); END`
	// Nothing is written to the expectation after its reservation.
	respawnNoClaim = `CREATE TEMP TRIGGER respawn_claim BEFORE UPDATE OF transport_json ON valve_actuation_expectations
		BEGIN SELECT RAISE(ABORT,'respawn crash'); END`
	// The one-time intent keeps the state its reservation wrote.
	respawnNoIntent = `CREATE TEMP TRIGGER respawn_intent BEFORE UPDATE OF state ON valve_once_dispatch_intents
		WHEN NEW.state<>'ATTEMPTED' BEGIN SELECT RAISE(ABORT,'respawn crash'); END`
	// The cloud answer is not stored.
	respawnNoAnswer = `CREATE TEMP TRIGGER respawn_answer BEFORE INSERT ON command_ack_outbox
		BEGIN SELECT RAISE(ABORT,'respawn crash'); END`
	// The ledger keeps the owner IN_PROGRESS.
	respawnNoSettle = `CREATE TEMP TRIGGER respawn_settle BEFORE UPDATE OF result ON applied_commands
		BEGIN SELECT RAISE(ABORT,'respawn crash'); END`
)

var errRespawnReplyLost = status.Error(codes.DeadlineExceeded, "test response lost")

func respawnFrame(port int, data string) string {
	return fmt.Sprintf("%s %d %s confirmed=false", dispatchDevice, port, data)
}

func (r *stockRadio) wantFrames(t *testing.T, step string, want ...string) {
	t.Helper()
	if _, frames := r.takeAll(); !slices.Equal(frames, want) {
		t.Fatalf("%s: radio received %q, want %q", step, frames, want)
	}
}

func respawnWant(t *testing.T, b *backend, query, want string) {
	t.Helper()
	if got := jwrDB(t, b, query); got != want {
		t.Fatalf("%s = %q, want %q", query, got, want)
	}
}

// respawnReopen closes the database file and reopens it under a new backend,
// as the next process does.
func respawnReopen(t *testing.T, b *backend) *backend {
	t.Helper()
	path := b.db.path
	if err := b.db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := openDB(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return &backend{db: db}
}

func respawnTick(t *testing.T, b *backend, name string) {
	t.Helper()
	if err := b.tick(t.Context(), name); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
}

func respawnLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logs bytes.Buffer
	saved := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(saved) })
	return &logs
}

var respawnStamp = regexp.MustCompile(`\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}\.\d{3}Z`)

// respawnElapse lets d pass for the one-time path. The stock clock cannot be
// set, so every stored instant moves back by d instead, markers and JSON too.
func respawnElapse(t *testing.T, b *backend, d time.Duration) {
	t.Helper()
	for _, c := range []struct{ table, column string }{
		{"valve_schedules", "fire_at"}, {"valve_once_dispatch_intents", "attempted_at"},
		{"valve_actuation_expectations", "commanded_at"}, {"valve_actuation_expectations", "expected_close_at"},
		{"valve_actuation_expectations", "created_at"}, {"valve_actuation_expectations", "transport_json"},
		{"actuator_log", "reason"}, {"actuator_log", "created_at"},
	} {
		rows, err := b.db.QueryContext(t.Context(), "SELECT rowid,"+c.column+" FROM "+c.table+" WHERE "+c.column+" IS NOT NULL")
		if err != nil {
			t.Fatal(err)
		}
		stored := map[int64]string{}
		for rows.Next() {
			var id int64
			var text string
			if err := rows.Scan(&id, &text); err != nil {
				t.Fatal(err)
			}
			stored[id] = text
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		rows.Close()
		for id, text := range stored {
			moved := respawnStamp.ReplaceAllStringFunc(text, func(s string) string { return valveISO(dailyInstant(s).Add(-d)) })
			dailyExec(t, b, "UPDATE "+c.table+" SET "+c.column+"=? WHERE rowid=?", moved, id)
		}
	}
}

// respawnOneUTCDay runs a scenario whose ticks must share one UTC date and
// repeats it on a new farm when midnight passed meanwhile. The scenario
// returns what it found instead of failing.
func respawnOneUTCDay(t *testing.T, scenario func(*testing.T) string) {
	t.Helper()
	for range 3 {
		day := time.Now().UTC().Format(time.DateOnly)
		problem := scenario(t)
		if day == time.Now().UTC().Format(time.DateOnly) {
			if problem != "" {
				t.Fatal(problem)
			}
			return
		}
	}
	t.Fatal("no run stayed within one UTC day")
}

func respawnSeedOnce(t *testing.T, b *backend) {
	t.Helper()
	dailyExec(t, b, `INSERT INTO valve_schedules(schedule_uuid,device_eui,kind,fire_at,duration_minutes,timezone,enabled,once_state)
		VALUES(?,?,'ONCE',?,5,'UTC',1,'PENDING')`, respawnOnceID, dispatchDevice, valveISO(time.Now().Add(-time.Minute)))
}

// A one-time open is sent at most once whatever the crash point: each row
// crashes valve-once-tick there, then starts five times, 5 s apart.
func TestValveOnceRestartNeverResends(t *testing.T) {
	const (
		schedule = "SELECT once_state FROM valve_schedules WHERE schedule_uuid='" + respawnOnceID + "'"
		intent   = "SELECT state FROM valve_once_dispatch_intents WHERE schedule_uuid='" + respawnOnceID + "'"
		phase    = "SELECT COALESCE(json_extract(transport_json,'$.phase'),'none') FROM valve_actuation_expectations"
		proof    = "SELECT COALESCE(json_extract(transport_json,'$.proof'),'none') FROM valve_actuation_expectations"
		owner    = "SELECT expectation_id||' '||command_id FROM valve_actuation_expectations"
		markers  = "SELECT count(*) FROM actuator_log WHERE reason LIKE 'one_time_open:" + respawnOnceID + ":%'"
		skips    = "SELECT count(*) FROM irrigation_events WHERE reason='one_time_uncertain' AND action='SKIP'"
	)
	open := respawnFrame(2, "4105")
	for _, tc := range []struct {
		name string
		// noTick leaves the schedule due with no intent.
		noTick bool
		crash  []string
		lost   bool
		// first is what the crashed process sent; state its intent and phase.
		first []string
		state [2]string
		// queued puts the matching frame in the device queue.
		queued bool
		// resumed is what the five starts send together.
		resumed []string
		proof   string
	}{
		{name: "due without an intent", noTick: true, resumed: []string{open}, proof: "receipt"},
		{name: "reserved before the attempt claim", crash: []string{respawnNoClaim, respawnNoIntent},
			state: [2]string{"ATTEMPTED", "none"}, resumed: []string{open}, proof: "receipt"},
		// The rows are the same on either side of the enqueue: this frame may
		// or may not have reached the radio.
		{name: "attempted with an empty device queue", crash: []string{respawnNoReply, respawnNoIntent}, lost: true,
			first: []string{open}, state: [2]string{"ATTEMPTED", "ATTEMPTED"}},
		{name: "attempted with the frame in the device queue", crash: []string{respawnNoReply, respawnNoIntent}, lost: true,
			first: []string{open}, state: [2]string{"ATTEMPTED", "ATTEMPTED"}, queued: true, proof: "queue"},
		{name: "accepted before the schedule fired", crash: []string{respawnNoIntent},
			first: []string{open}, state: [2]string{"ATTEMPTED", "ACCEPTED"}, proof: "receipt"},
		{name: "reply lost", lost: true, first: []string{open}, state: [2]string{"UNKNOWN", "UNKNOWN"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			respawnLog(t)
			newClockRig(t)
			b := newHistoryWorkspacesBackend(t, "0", respawnZone, respawnPair)
			radio := startStockRadio(t)
			respawnSeedOnce(t, b)
			var reserved string
			if !tc.noTick {
				historyRun(t, b, tc.crash...)
				if tc.lost {
					radio.refuse(nil, errRespawnReplyLost)
				}
				respawnTick(t, b, "valve-once-tick")
				radio.wantFrames(t, "crashed process", tc.first...)
				respawnWant(t, b, schedule, "PENDING")
				respawnWant(t, b, intent, tc.state[0])
				respawnWant(t, b, phase, tc.state[1])
				respawnWant(t, b, markers, "0")
				reserved = jwrDB(t, b, owner)
			}
			radio.refuse(nil, nil)
			if tc.queued {
				radio.queue = []*api.DeviceQueueItem{{Id: "6f1d1c2e-4b6a-4f7e-9c3a-2b1d0e9f8a7c", DevEui: dispatchDevice, FPort: 2, Data: []byte{0x41, 5}}}
			}
			start := func() {
				t.Helper()
				b = respawnReopen(t, b)
				respawnElapse(t, b, 5*time.Second)
				respawnTick(t, b, "valve-once-tick")
			}
			for range 5 {
				start()
			}
			radio.wantFrames(t, "five starts", tc.resumed...)
			respawnWant(t, b, "SELECT count(*) FROM valve_actuation_expectations", "1")
			if reserved != "" {
				respawnWant(t, b, owner, reserved)
			}
			if tc.proof != "" {
				respawnWant(t, b, schedule, "FIRED")
				respawnWant(t, b, proof, tc.proof)
				respawnWant(t, b, markers, "1")
				respawnWant(t, b, skips, "0")
				return
			}
			// Uncertain: it waits for evidence, then skips at once_confirm_by,
			// 25 minutes after the attempt, and still sends nothing.
			respawnWant(t, b, schedule, "PENDING")
			respawnWant(t, b, intent, "UNKNOWN")
			respawnWant(t, b, "SELECT json_extract(transport_json,'$.once_confirm_by') IS NOT NULL FROM valve_actuation_expectations", "1")
			respawnElapse(t, b, 25*time.Minute)
			for range 2 {
				start()
			}
			radio.wantFrames(t, "after the deadline")
			respawnWant(t, b, schedule, "SKIPPED")
			respawnWant(t, b, skips, "1")
			respawnWant(t, b, markers, "0")
		})
	}
}

// The accepted limit for a cloud CLOSE that a crash interrupts between its
// reservation and its answer: it is sent at most once. A CLOSE has no ledger
// owner, so after the restart every redelivery stops on the reservation, sends
// nothing and gives the cloud no answer. If the crash came before the enqueue,
// the valve stays open until its own timer. A new CLOSE is sent.
func TestSyncPendingDispatchCloseRestartUnanswered(t *testing.T) {
	closing := strings.Replace(actorInput, `"commandType":"VALVE_COMMAND"`, `"commandType":"CLOSE"`, 1)
	again := strings.ReplaceAll(strings.Replace(closing, `"commandId":9`, `"commandId":10`, 1), ownerEvent, boundOtherEvent)
	const reservation = "SELECT count(*)||' '||COALESCE(json_extract(transport_json,'$.phase'),'none') FROM valve_actuation_expectations WHERE command_id='9'"
	for _, tc := range []struct {
		name  string
		crash []string
		lost  bool
		sent  int
		phase string
	}{
		{"before the enqueue", []string{respawnNoClaim, respawnNoAnswer}, false, 0, "none"},
		{"after the enqueue", []string{respawnNoReply, respawnNoAnswer}, true, 1, "ATTEMPTED"},
		{"before the answer", []string{respawnNoAnswer}, false, 1, "ACCEPTED"},
		{"reply lost", []string{respawnNoAnswer}, true, 1, "UNKNOWN"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := respawnLog(t)
			newClockRig(t)
			h, radio, published := freshValveRig(t)
			historyRun(t, h.b, tc.crash...)
			radio.lost = tc.lost
			h.dispatchFresh(closing)
			if radio.sent() != tc.sent || tc.sent == 1 && !bytes.Equal(radio.frames[0], []byte{1, 0x30}) || len(*published) != 0 {
				t.Fatalf("crashed process: frames %x, published %v", radio.frames, *published)
			}
			h.check(reservation, "1 "+tc.phase)
			radio.lost = false
			before := transportSnapshot(t, h.b, true)
			for start := 1; start <= 2; start++ {
				published = restartBackend(h.cycleRig)
				logs.Reset()
				h.dispatchFresh(closing)
				if radio.sent() != tc.sent {
					t.Fatalf("start %d sent the CLOSE again: %x", start, radio.frames)
				}
				if !strings.Contains(logs.String(), "stopped: valve expectation without ledger owner") {
					t.Fatalf("start %d: %s", start, logs)
				}
				if len(*published) != 0 || fmt.Sprint(transportSnapshot(t, h.b, true)) != fmt.Sprint(before) {
					t.Fatalf("start %d answered or changed the command: %v", start, *published)
				}
			}
			h.check("SELECT count(*) FROM applied_commands WHERE command_id='9'", "0")
			h.check("SELECT count(*) FROM command_ack_outbox WHERE command_id='9'", "0")

			h.dispatchFresh(again)
			if radio.sent() != tc.sent+1 || !bytes.Equal(radio.frames[tc.sent], []byte{1, 0x30}) {
				t.Fatalf("new CLOSE: frames %x", radio.frames)
			}
		})
	}
}

// The day is stamped before the dispatch, so a second 06:00 tick on the same
// UTC date sends nothing, also when the first dispatch failed.
func TestDailyScheduleSecondTickSameDaySendsNothing(t *testing.T) {
	const tick = "daily-schedule-0600"
	const events = "SELECT COALESCE(group_concat(action||' '||reason,','),'') FROM (SELECT action,reason FROM irrigation_events ORDER BY id)"
	const stamped = "SELECT COALESCE(max(last_triggered_at>=strftime('%Y-%m-%dT%H:%M:%fZ','now','-1 minute')),0) FROM irrigation_schedules"
	open := respawnFrame(2, "4114")
	for _, tc := range []struct {
		name  string
		app   string
		lost  bool
		first []string
	}{
		{"accepted", "synthetic-actuators", false, []string{open}},
		{"dispatch failed after the stamp", "", false, nil},
		{"reply lost", "synthetic-actuators", true, []string{open}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			respawnOneUTCDay(t, func(t *testing.T) string {
				respawnLog(t)
				newClockRig(t)
				b := newHistoryWorkspacesBackend(t, "0", respawnZone, respawnPair, respawnDaily)
				radio := startStockRadio(t)
				dailyExec(t, b, "INSERT INTO device_data(deveui,recorded_at,swt_1) VALUES(?,?,50)", respawnProbe, valveISO(time.Now()))

				t.Setenv("CHIRPSTACK_APP_ACTUATORS", tc.app)
				if tc.lost {
					radio.refuse(nil, errRespawnReplyLost)
				}
				respawnTick(t, b, tick)
				_, first := radio.takeAll()
				stamp, decided := jwrDB(t, b, stamped), jwrDB(t, b, events)

				// The transport works again: only the stamp holds the send back.
				t.Setenv("CHIRPSTACK_APP_ACTUATORS", "synthetic-actuators")
				radio.refuse(nil, nil)
				b = respawnReopen(t, b)
				respawnTick(t, b, tick)
				_, second := radio.takeAll()
				repeated := jwrDB(t, b, events)

				// Control: with yesterday's stamp the same farm waters.
				dailyExec(t, b, "UPDATE irrigation_schedules SET last_triggered_at=?", valveISO(time.Now().Add(-24*time.Hour)))
				respawnTick(t, b, tick)
				_, control := radio.takeAll()

				const watered = "IRRIGATE scheduler_threshold"
				switch {
				case !slices.Equal(first, tc.first) || stamp != "1" || decided != watered:
					return fmt.Sprintf("first tick: frames %q, stamped %s, events %s", first, stamp, decided)
				case len(second) != 0 || repeated != watered+",SKIP clock_jump_backward_suppressed":
					return fmt.Sprintf("second tick: frames %q, events %s", second, repeated)
				case !slices.Equal(control, []string{open}):
					return fmt.Sprintf("control: frames %q", control)
				}
				return ""
			})
		})
	}
}

// One database holds a row in flight for every sender that a start reaches.
// Five starts run all valve ticks and a redelivered poll and send no frame.
func TestRepeatedStartSendsNoValveFrame(t *testing.T) {
	ticks := []string{"strega-reconciliation-tick", "valve-once-tick", "conditional-due-tick",
		"valve-observe-tick", "valve-clock-tick", "daily-schedule-0600"}
	closing := strings.ReplaceAll(strings.Replace(strings.Replace(actorInput, `"commandType":"VALVE_COMMAND"`, `"commandType":"CLOSE"`, 1),
		`"commandId":9`, `"commandId":10`, 1), ownerEvent, boundOtherEvent)
	push := func(id, purpose, port, hex, phase string) string {
		return `INSERT INTO valve_schedule_pushes(push_id,device_eui,purpose,fport,payload_hex,transport_json) VALUES('` + id + `','` + dispatchDevice +
			`','` + purpose + `',` + port + `,'` + hex + `','{"phase":"` + phase + `","attempted_at":"2026-01-01T12:00:00.000Z"}')`
	}
	// The marker names the pushes, as if the snapshot was still to be sent.
	marker := `INSERT OR REPLACE INTO app_settings(key,value) VALUES('` + pendingValvePlan + dispatchDevice +
		`','{"edited_at":"2026-01-01T12:00:00.000Z","push_ids":["plan-a","plan-b","plan-c"]}')`
	open, daily := respawnFrame(2, "4105"), respawnFrame(2, "4114")

	respawnOneUTCDay(t, func(t *testing.T) string {
		logs := respawnLog(t)
		newClockRig(t)
		h, _, _ := freshValveRig(t)
		radio := startStockRadio(t)
		// The rig's probe is an LSN50, whose SWT needs Chameleon rows.
		historyRun(t, h.b, respawnDaily, "UPDATE devices SET type_id='KIWI_SENSOR' WHERE deveui='"+respawnProbe+"'")

		// A cloud open, a cloud CLOSE and a one-time open crash while the radio
		// call is out.
		historyRun(t, h.b, respawnNoReply, respawnNoIntent, respawnNoAnswer, respawnNoSettle)
		radio.refuse(nil, errRespawnReplyLost)
		h.dispatchFresh(actorInput)
		h.dispatchFresh(closing)
		respawnSeedOnce(t, h.b)
		respawnTick(t, h.b, "valve-once-tick")
		radio.wantFrames(t, "crashed process", open, respawnFrame(1, "30"), open)
		h.check("SELECT group_concat(COALESCE(json_extract(transport_json,'$.phase'),'none')) FROM valve_actuation_expectations", "ATTEMPTED,ATTEMPTED,ATTEMPTED")
		h.check("SELECT group_concat(command_id||' '||result) FROM applied_commands", "9 IN_PROGRESS")
		h.check("SELECT state FROM valve_once_dispatch_intents", "ATTEMPTED")
		radio.refuse(nil, nil)

		historyRun(t, h.b, push("plan-a", "WEEKDAY_PLAN", "14", "00", "ATTEMPTED"), push("plan-b", "WEEKDAY_PLAN", "15", "00", "UNKNOWN"),
			push("plan-c", "SCHEDULER_STATUS", "21", "32", "ACCEPTED"), push("clock", "CLOCK_SYNC", "12", "00", "ATTEMPTED"),
			"UPDATE valve_schedule_pushes SET queued_at=datetime('now')")
		dailyExec(t, h.b, "UPDATE irrigation_schedules SET last_triggered_at=?", valveISO(time.Now()))
		dailyExec(t, h.b, "INSERT INTO device_data(deveui,recorded_at,swt_1) VALUES(?,?,50)", respawnProbe, valveISO(time.Now()))

		for start := 1; start <= 5; start++ {
			restartBackend(h.cycleRig)
			historyRun(t, h.b, marker)
			respawnElapse(t, h.b, 5*time.Second)
			for _, name := range ticks {
				respawnTick(t, h.b, name)
				if _, frames := radio.takeAll(); len(frames) != 0 {
					return fmt.Sprintf("start %d: %s sent %q", start, name, frames)
				}
			}
			logs.Reset()
			h.dispatchFresh(actorInput + "," + closing)
			if _, frames := radio.takeAll(); len(frames) != 0 {
				return fmt.Sprintf("start %d: the redelivered poll sent %q", start, frames)
			}
			if !strings.Contains(logs.String(), "command=10 stopped: valve expectation without ledger owner") {
				return fmt.Sprintf("start %d: the CLOSE was not redelivered: %s", start, logs)
			}
		}
		// Every sender looked at its row and left it unsent.
		if got := jwrDB(t, h.b, "SELECT count(*) FROM irrigation_events WHERE reason='clock_jump_backward_suppressed'"); got != "5" {
			return "suppressed daily checks: " + got
		}
		h.check("SELECT once_state FROM valve_schedules", "PENDING")
		h.check("SELECT count(*) FROM valve_actuation_expectations", "3")
		h.check("SELECT group_concat(state) FROM valve_schedule_pushes", "QUEUED,QUEUED,QUEUED,QUEUED")

		// Control: without its record each sender does send on the next start,
		// so the silence above is not a tick that never reached the radio.
		for _, c := range []struct {
			tick string
			sql  []string
			want string
		}{
			{"valve-once-tick", []string{"DELETE FROM valve_actuation_expectations WHERE trigger='one_time'", "DELETE FROM valve_once_dispatch_intents"}, open},
			{"daily-schedule-0600", []string{"UPDATE irrigation_schedules SET last_triggered_at=NULL"}, daily},
			{"valve-clock-tick", []string{"UPDATE valve_schedule_pushes SET transport_json=NULL WHERE push_id='plan-a'", marker}, respawnFrame(14, "00")},
		} {
			restartBackend(h.cycleRig)
			historyRun(t, h.b, c.sql...)
			respawnTick(t, h.b, c.tick)
			if _, frames := radio.takeAll(); !slices.Equal(frames, []string{c.want}) {
				return fmt.Sprintf("control %s sent %q, want %s", c.tick, frames, c.want)
			}
		}
		return ""
	})
}
