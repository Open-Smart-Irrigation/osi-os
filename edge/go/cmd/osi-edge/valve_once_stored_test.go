package main

import (
	"context"
	"testing"
	"time"
)

// workers.js correctLateOnceOpens reads expectation_id back through
// node-sqlite3: a BLOB id is a Buffer, updateOwnerTransportTx binds it back
// as a BLOB (so the proof lands on its row), and the IRRIGATE payload writes
// it as JSON.stringify writes a Buffer. Go scanned the id as text, so its
// proof update matched no row and its payload carried the decoded string
// (inventory mutation pass: blob-text on
// valve_actuation_expectations.expectation_id in r6-mut-once-padded-key).
func TestLateValveOnceKeepsBlobExpectationID(t *testing.T) {
	ctx := context.Background()
	path := copySeed(t, t.TempDir())
	db, err := openTestFarmDB("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Now().UTC()
	at := func(minutes int) string { return valveISO(now.Add(time.Duration(minutes) * time.Minute)) }
	const eui = "A8404100000000B5"
	const expectation = "ee000000-0000-4000-8000-0000000000b5"
	const command = "cd000000-0000-4000-8000-0000000000b5"
	const schedule = "ceaa2200-0000-4000-8000-0000000000b5"
	for _, stmt := range []struct {
		sql  string
		args []any
	}{
		{"INSERT INTO users(id,username,password_hash,created_at) VALUES (1,'farmer','synthetic','2026-11-23')", nil},
		{"INSERT INTO irrigation_zones(id,name,user_id,timezone,zone_uuid,created_at,updated_at) VALUES (1,'Timer zone',1,'UTC','0b8f6a3e-6c1a-4f61-9a43-2f1d8b3e9cb1','2026-11-23T06:00:00.000Z','2026-11-23T06:00:00.000Z')", nil},
		{"INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,current_state,created_at,updated_at,claimed_at) VALUES (?,'Late','STREGA_VALVE',1,1,'CLOSED','2026-11-23T06:00:00.000Z','2026-11-23T06:00:00.000Z','2026-11-23T06:00:00.000Z')", []any{eui}},
		{"INSERT INTO valve_schedules(schedule_uuid,device_eui,kind,fire_at,duration_minutes,timezone,enabled,once_state) VALUES (?,?,'ONCE',?,8,'UTC',1,'SKIPPED')", []any{schedule, eui, at(-10)}},
		{"INSERT INTO valve_once_dispatch_intents(schedule_uuid,device_eui,command_id,state,attempted_at) VALUES (?,?,?,'SKIPPED',?)", []any{schedule, eui, command, at(-10)}},
		{`INSERT INTO valve_actuation_expectations(expectation_id,device_eui,zone_id,command_id,commanded_at,commanded_duration_seconds,
			expected_close_at,volume_source,reconciliation_state,observed_open_at,created_at,transport_json)
			VALUES (?,?,1,?,?,480,?,'unknown','PENDING_OBSERVATION',?,?,json_object('once_settlement','uncertain',
			'once_confirm_by',?,'once_interval_minutes',10,'attempted_at',?,'phase','UNKNOWN'))`,
			[]any{[]byte(expectation), eui, command, at(-10), at(8), at(-8), at(-10), at(30), at(-10)}},
	} {
		if _, err := db.ExecContext(ctx, stmt.sql, stmt.args...); err != nil {
			t.Fatal(err)
		}
	}
	b := &backend{db: db}
	if err := b.correctLateValveOnce(ctx, storedOf(eui), now); err != nil {
		t.Fatal(err)
	}
	var proof any
	if err := db.QueryRowContext(ctx, "SELECT json_extract(transport_json,'$.proof') FROM valve_actuation_expectations WHERE typeof(expectation_id)='blob'").Scan(&proof); err != nil {
		t.Fatal(err)
	}
	if proof != "observed_open" {
		t.Errorf("BLOB expectation proof = %v, want observed_open", proof)
	}
	var idType, idJSON any
	err = db.QueryRowContext(ctx, `SELECT json_type(payload_json,'$.expectation_id'),json_extract(payload_json,'$.expectation_id.type')
		FROM irrigation_events WHERE reason='one_time_open_reported_late'`).Scan(&idType, &idJSON)
	if err != nil {
		t.Fatal(err)
	}
	if idType != "object" || idJSON != "Buffer" {
		t.Errorf("payload expectation_id = %v/%v, want a Buffer object", idType, idJSON)
	}
}
