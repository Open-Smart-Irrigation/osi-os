package main

import (
	"context"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"osi-edge/internal/jsvalue"
)

// Synthetic expectation rows for the 6a ticks: membershipValve in zone 11
// on a linked gateway; vae overrides the defaults column by column.
type vae map[string]string

func (v vae) sql() string {
	row := map[string]string{"device_eui": "'" + membershipValve + "'", "zone_id": "11", "command_id": "NULL",
		"commanded_at": "'2026-01-04T05:00:00.000Z'", "commanded_duration_seconds": "600",
		"expected_close_at": "'2026-01-04T05:10:00.000Z'", "volume_source": "'unknown'",
		"reconciliation_state": "'PENDING_OBSERVATION'", "created_at": "'2026-01-04T05:00:00.000Z'",
		"trigger": "'manual'", "transport_json": "NULL"}
	maps.Copy(row, v)
	keys := slices.Sorted(maps.Keys(row))
	values := make([]string, len(keys))
	for i, k := range keys {
		values[i] = row[k]
	}
	return "INSERT INTO valve_actuation_expectations(" + strings.Join(keys, ",") + ") VALUES(" + strings.Join(values, ",") + ")"
}

func observeRig(t *testing.T, sql ...string) *backend {
	t.Helper()
	return membershipBackend(t, "", append([]string{membershipLinked}, sql...)...)
}

func observeTick(t *testing.T, b *backend, name string) {
	t.Helper()
	if err := b.tick(context.Background(), name); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
}

const legacyTransportWant = `{"x":1,"physical_run":{"version":1,"source":"explicit_report","earliest_possible_start_at":null,` +
	`"latest_possible_end_at":null,"legacy_v1_compatibility":{"version":1,"source":"preexisting_on_valve_schedule",` +
	`"expectation_id":"legacy","commanded_at":"2026-01-04T05:00:00.000Z","commanded_duration_seconds":600,` +
	`"expected_close_at":"2026-01-04T05:10:00.000Z"}}}`

func legacyRow(extra vae) string {
	row := vae{"expectation_id": "'legacy'", "trigger": "'on_valve_schedule'", "observed_open_at": "'2026-01-04T05:00:30.000Z'",
		"reconciliation_state": "'OBSERVED_RUNNING'", "transport_json": `'{"x":1}'`}
	maps.Copy(row, extra)
	return row.sql()
}

// workers.js recoverValveObservation: exactly one v1-compatible legacy run
// on a valve without a reported watermark is adopted, once.
func TestValveObserveAdoptsLegacyRun(t *testing.T) {
	b := observeRig(t, legacyRow(nil))
	observeTick(t, b, "valve-observe-tick")
	membershipRead(t, b, "SELECT transport_json FROM valve_actuation_expectations", legacyTransportWant)
	control := `{"observation":{"state":"OPEN","physical_run_id":"legacy","uncertain":false,"last_reported_at":"2026-01-04T05:00:30.000Z"}}`
	membershipRead(t, b, "SELECT conditional_control_json FROM valve_settings WHERE device_eui='"+membershipValve+"'", control)
	membershipRead(t, b, "SELECT updated_at IS NOT NULL FROM valve_settings", "1")
	// The adoption emits nothing of its own; the volume backfill finds no rate.
	membershipRead(t, b, "SELECT count(*) FROM sync_outbox WHERE aggregate_type IN ('VALVE_RUNTIME','VALVE_ACTUATION')", "0")
	// A watermark makes the next tick read-only.
	b.historyExec(t, "UPDATE valve_actuation_expectations SET transport_json='{\"x\":2}'")
	observeTick(t, b, "valve-observe-tick")
	membershipRead(t, b, "SELECT transport_json FROM valve_actuation_expectations", `{"x":2}`)
	membershipRead(t, b, "SELECT conditional_control_json FROM valve_settings", control)
}

// The existing control keeps its keys and their order; a non-canonical
// observed_open_at is adopted without a watermark.
func TestValveObserveAdoptionKeepsControl(t *testing.T) {
	b := observeRig(t, legacyRow(vae{"observed_open_at": "'2026-01-04 05:00:30'"}),
		`INSERT INTO valve_settings(device_eui,conditional_control_json) VALUES('`+membershipValve+`','{"mode":"FIXED","observation":{"uncertain":true,"last_reported_at":"","note":7}}')`)
	observeTick(t, b, "valve-observe-tick")
	membershipRead(t, b, "SELECT conditional_control_json FROM valve_settings",
		`{"mode":"FIXED","observation":{"uncertain":false,"last_reported_at":"","note":7,"state":"OPEN","physical_run_id":"legacy"}}`)
	membershipRead(t, b, "SELECT transport_json FROM valve_actuation_expectations", legacyTransportWant)
}

func TestValveObserveLegacyRefusals(t *testing.T) {
	for name, sql := range map[string][]string{
		"ambiguous":       {legacyRow(nil), legacyRow(vae{"expectation_id": "'legacy-2'", "observed_open_at": "'2026-01-04T05:01:00.000Z'"})},
		"not canonical":   {legacyRow(vae{"commanded_at": "'2026-01-04 05:00:00'"})},
		"duration text":   {legacyRow(vae{"commanded_duration_seconds": "'600s'"})},
		"duration zero":   {legacyRow(vae{"commanded_duration_seconds": "0"})},
		"marked":          {legacyRow(vae{"transport_json": `'{"physical_run":{"version":1}}'`})},
		"malformed":       {legacyRow(vae{"transport_json": `'{'`})},
		"array transport": {legacyRow(vae{"transport_json": `'[]'`})},
		"command":         {legacyRow(vae{"command_id": "'open-1'"})},
		"closed":          {legacyRow(vae{"observed_close_at": "'2026-01-04T05:10:00.000Z'"})},
		"not opened":      {legacyRow(vae{"observed_open_at": "NULL"})},
		"other trigger":   {legacyRow(vae{"trigger": "'unexplained'"})},
		"complete":        {legacyRow(vae{"reconciliation_state": "'OBSERVED_COMPLETE'"})},
		"watermark": {legacyRow(nil), `INSERT INTO valve_settings(device_eui,conditional_control_json)
			VALUES('` + membershipValve + `','{"observation":{"last_reported_at":"2026-01-04T05:00:00.000Z"}}')`},
	} {
		t.Run(name, func(t *testing.T) {
			b := observeRig(t, sql...)
			before := jwrDB(t, b, "SELECT json_group_array(json_array(expectation_id,transport_json)) FROM valve_actuation_expectations")
			settings := jwrDB(t, b, "SELECT json_group_array(json_array(device_eui,conditional_control_json,updated_at)) FROM valve_settings")
			observeTick(t, b, "valve-observe-tick")
			membershipRead(t, b, "SELECT json_group_array(json_array(expectation_id,transport_json)) FROM valve_actuation_expectations", before)
			membershipRead(t, b, "SELECT json_group_array(json_array(device_eui,conditional_control_json,updated_at)) FROM valve_settings", settings)
		})
	}
}

// One malformed control throws out of runObserveTick before the backfill,
// as the adapter's single try block does; nothing is recorded as an error.
func TestValveObserveMalformedControlStopsBackfill(t *testing.T) {
	b := observeRig(t, legacyRow(nil), vae{"expectation_id": "'loose'", "trigger": "NULL"}.sql(),
		`INSERT INTO valve_settings(device_eui,conditional_control_json) VALUES('`+membershipValve+`','{"opaque":{}}')`)
	observeTick(t, b, "valve-observe-tick")
	membershipRead(t, b, "SELECT count(*) FROM valve_actuation_expectations WHERE trigger IS NULL", "1")
	membershipRead(t, b, "SELECT transport_json FROM valve_actuation_expectations WHERE expectation_id='legacy'", `{"x":1}`)
	if v := b.errorCounts.value(); v.Kind != jsvalue.Undefined {
		t.Fatalf("error counted: %s", valveJSON(v))
	}
	b.historyExec(t, "UPDATE valve_settings SET conditional_control_json='{}'")
	observeTick(t, b, "valve-observe-tick")
	membershipRead(t, b, "SELECT trigger FROM valve_actuation_expectations WHERE expectation_id='loose'", "manual")
}

// An invalid valve EUI throws invalid_device_eui before any write.
func TestValveObserveInvalidValve(t *testing.T) {
	b := observeRig(t, vae{"expectation_id": "'loose'", "trigger": "NULL"}.sql(),
		`INSERT INTO devices(deveui,name,type_id,user_id,created_at,updated_at) VALUES('A84041000000000Z','Bad','STREGA_VALVE',1,'2026-01-01','2026-01-01')`)
	if err := b.valveObserveSteps(context.Background()); err != errInvalidValveEUI {
		t.Fatal(err)
	}
	membershipRead(t, b, "SELECT count(*) FROM valve_actuation_expectations WHERE trigger IS NULL", "1")
}

// workers.js runTriggerBackfill: one_time, cloud_command, trigger_based
// (scheduler_ actuator_log within two minutes, either side, inclusive),
// otherwise manual; one runtime emit per device; an archive per touched
// terminal row.
func TestValveTriggerBackfill(t *testing.T) {
	b := observeRig(t,
		vae{"expectation_id": "'once'", "command_id": "'cmd-once'", "trigger": "NULL", "reconciliation_state": "'OBSERVED_COMPLETE'",
			"observed_open_at": "'2026-01-04T05:00:10.000Z'", "observed_close_at": "'2026-01-04T05:10:00.000Z'"}.sql(),
		vae{"expectation_id": "'cloud'", "command_id": "'cmd-cloud'", "trigger": "NULL", "commanded_at": "'2026-01-04T04:00:00.000Z'"}.sql(),
		vae{"expectation_id": "'sched'", "trigger": "NULL", "commanded_at": "'2026-01-04T03:00:00.000Z'"}.sql(),
		vae{"expectation_id": "'edge'", "trigger": "NULL", "commanded_at": "'2026-01-04T02:00:00.000Z'"}.sql(),
		vae{"expectation_id": "'late'", "trigger": "NULL", "commanded_at": "'2026-01-04T01:00:00.000Z'", "command_id": "'cmd-x'"}.sql(),
		vae{"expectation_id": "'set'", "trigger": "'conditional'", "commanded_at": "'2026-01-04T00:00:00.000Z'"}.sql(),
		`INSERT INTO irrigation_events(user_id,irrigation_zone_id,action,reason,payload_json) VALUES(1,11,'OPEN','one_time_open','{"command_id":"cmd-once"}')`,
		`INSERT INTO applied_commands(command_id,device_eui,command_type,applied_at,result) VALUES('cmd-cloud','`+membershipValve+`','OPEN_VALVE','2026-01-04T04:00:00.000Z','APPLIED')`,
		`INSERT INTO actuator_log(deveui,action,reason,created_at) VALUES('a840410000000001','OPEN','scheduler_weekly','2026-01-04T03:01:30.000Z'),
			('A840410000000001','OPEN','scheduler_weekly','2026-01-04T02:02:00.000Z'),
			('A840410000000001','OPEN','scheduler_weekly','2026-01-04T01:02:01.000Z'),
			('A840410000000001','OPEN','manual_open','2026-01-04T00:59:00.000Z')`)
	observeTick(t, b, "valve-observe-tick")
	membershipRead(t, b, "SELECT group_concat(expectation_id||'='||trigger,' ') FROM (SELECT * FROM valve_actuation_expectations ORDER BY commanded_at DESC)",
		"once=one_time cloud=cloud_command sched=trigger_based edge=trigger_based late=manual set=conditional")
	membershipRead(t, b, "SELECT count(*) FROM sync_outbox WHERE op='VALVE_RUNTIME_CHANGED'", "1")
	membershipRead(t, b, "SELECT group_concat(aggregate_key) FROM sync_outbox WHERE op='VALVE_ACTUATION_ARCHIVED'", "once")
	payload, err := jsvalue.Parse([]byte(jwrDB(t, b, "SELECT payload_json FROM sync_outbox WHERE op='VALVE_ACTUATION_ARCHIVED'")))
	if err != nil {
		t.Fatal(err)
	}
	jwrWant(t, payload, `"one_time"`, "trigger")
	jwrWant(t, payload, `"COMPLETED"`, "status")
	// A second tick finds nothing and emits nothing.
	observeTick(t, b, "valve-observe-tick")
	membershipRead(t, b, "SELECT count(*) FROM sync_outbox WHERE op IN ('VALVE_RUNTIME_CHANGED','VALVE_ACTUATION_ARCHIVED')", "2")
}

// The LIMIT 200 batch takes the newest commanded_at first.
func TestValveTriggerBackfillBatch(t *testing.T) {
	var sql []string
	for i := 0; i < 201; i++ {
		sql = append(sql, vae{"expectation_id": "'r" + time.Duration(i).String() + "'", "trigger": "NULL",
			"commanded_at": "'" + valveISO(time.Date(2026, 1, 4, 0, 0, i, 0, time.UTC)) + "'"}.sql())
	}
	b := observeRig(t, sql...)
	if err := b.valveTriggerBackfill(context.Background()); err != nil {
		t.Fatal(err)
	}
	membershipRead(t, b, "SELECT group_concat(expectation_id) FROM valve_actuation_expectations WHERE trigger IS NULL", "r0s")
}

// The unknown-volume pass: valve rate first (its source, else estimated),
// then the zone calibration; Math.round; re-archive of a terminal row.
func TestValveVolumeBackfill(t *testing.T) {
	other := "A840410000000009"
	b := observeRig(t,
		vae{"expectation_id": "'valve'", "reconciliation_state": "'STALE_NO_OBSERVATION'"}.sql(),
		vae{"expectation_id": "'zone'", "device_eui": "'" + other + "'", "commanded_duration_seconds": "450"}.sql(),
		vae{"expectation_id": "'none'", "device_eui": "'" + other + "'", "zone_id": "12"}.sql(),
		vae{"expectation_id": "'zero'", "commanded_duration_seconds": "0"}.sql(),
		vae{"expectation_id": "'known'", "volume_source": "'measured'"}.sql(),
		`INSERT INTO valve_settings(device_eui,flow_rate_lpm) VALUES('`+membershipValve+`',12.5)`,
		`INSERT INTO zone_irrigation_calibration(zone_id,measured_flow_rate_lpm,measurement_method,measured_at,created_at,updated_at)
			VALUES(11,7,'bucket','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z')`)
	observeTick(t, b, "valve-observe-tick")
	membershipRead(t, b, `SELECT group_concat(expectation_id||':'||COALESCE(flow_rate_lpm,'-')||':'||COALESCE(flow_rate_source,'-')||':'||
		COALESCE(estimated_gross_liters,'-')||':'||volume_source,' ') FROM (SELECT * FROM valve_actuation_expectations ORDER BY expectation_id)`,
		"known:-:-:-:measured none:-:-:-:unknown valve:12.5:valve_estimated:125.0:estimated_duration_flow_rate "+
			"zero:-:-:-:unknown zone:7.0:zone_calibration:53.0:estimated_duration_flow_rate")
	payload, err := jsvalue.Parse([]byte(jwrDB(t, b, "SELECT payload_json FROM sync_outbox WHERE op='VALVE_ACTUATION_ARCHIVED'")))
	if err != nil {
		t.Fatal(err)
	}
	jwrWant(t, payload, `"valve"`, "expectation_id")
	jwrWant(t, payload, "125", "estimated_gross_liters")
	jwrWant(t, payload, `"estimated_duration_flow_rate"`, "volume_source")
	b.historyExec(t, "UPDATE valve_settings SET flow_rate_source='measured'")
	b.historyExec(t, "UPDATE valve_actuation_expectations SET volume_source='unknown' WHERE expectation_id='valve'")
	observeTick(t, b, "valve-observe-tick")
	membershipRead(t, b, "SELECT flow_rate_source FROM valve_actuation_expectations WHERE expectation_id='valve'", "valve_measured")
}

// workers.js commandObservationDeadline and the 1800 s grace, inclusive.
func TestStregaReconciliationDeadlines(t *testing.T) {
	snapshot := func(end string) string { return `'{"effect_snapshot":{"future_effect_end":"` + end + `"}}'` }
	b := observeRig(t,
		vae{"expectation_id": "'legacy'"}.sql(),
		vae{"expectation_id": "'running'", "reconciliation_state": "'OBSERVED_RUNNING'", "observed_open_at": "'2026-01-04T05:00:10.000Z'",
			"transport_json": snapshot("2026-01-04T05:05:00.000Z")}.sql(),
		vae{"expectation_id": "'sqlite'", "transport_json": snapshot("2026-01-04 05:05:00")}.sql(),
		vae{"expectation_id": "'phase'", "transport_json": `'{"phase":"ACCEPTED"}'`}.sql(),
		vae{"expectation_id": "'report'", "transport_json": `'{"physical_run":{"version":1,"source":"explicit_report","earliest_possible_start_at":null,"latest_possible_end_at":null}}'`}.sql(),
		vae{"expectation_id": "'broken'", "command_id": "'c'", "transport_json": `'{'`}.sql(),
		vae{"expectation_id": "'zero'", "commanded_duration_seconds": "0"}.sql(),
		vae{"expectation_id": "'unreadable'", "transport_json": snapshot("soon")}.sql(),
		vae{"expectation_id": "'done'", "reconciliation_state": "'OBSERVED_COMPLETE'"}.sql())
	states := func() string {
		return jwrDB(t, b, "SELECT group_concat(expectation_id||'='||reconciliation_state,' ') FROM (SELECT * FROM valve_actuation_expectations ORDER BY rowid)")
	}
	initial := states()
	edge := time.Date(2026, 1, 4, 5, 35, 0, 0, time.UTC)
	if err := b.reconcileStregaRows(context.Background(), edge); err != nil {
		t.Fatal(err)
	}
	if got := states(); got != initial {
		t.Fatal(got)
	}
	if err := b.reconcileStregaRows(context.Background(), edge.Add(time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	membershipRead(t, b, "SELECT group_concat(expectation_id||'='||reconciliation_state,' ') FROM (SELECT * FROM valve_actuation_expectations ORDER BY rowid)",
		strings.Replace(strings.Replace(initial, "running=OBSERVED_RUNNING", "running=STALE_OPEN_OBSERVED", 1),
			"sqlite=PENDING_OBSERVATION", "sqlite=STALE_NO_OBSERVATION", 1))
	if err := b.reconcileStregaRows(context.Background(), edge.Add(5*time.Minute+time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	membershipRead(t, b, "SELECT reconciliation_state FROM valve_actuation_expectations WHERE expectation_id='legacy'", "STALE_NO_OBSERVATION")
	membershipRead(t, b, "SELECT group_concat(aggregate_key) FROM (SELECT * FROM sync_outbox WHERE op='VALVE_ACTUATION_ARCHIVED' ORDER BY rowid)", "running,sqlite,legacy")
	membershipRead(t, b, "SELECT count(*) FROM sync_outbox WHERE op='VALVE_RUNTIME_CHANGED'", "3")
	payload, err := jsvalue.Parse([]byte(jwrDB(t, b, "SELECT payload_json FROM sync_outbox WHERE aggregate_key='running'")))
	if err != nil {
		t.Fatal(err)
	}
	jwrWant(t, payload, `"CLOSE_TIMEOUT"`, "status")
	payload, _ = jsvalue.Parse([]byte(jwrDB(t, b, "SELECT payload_json FROM sync_outbox WHERE aggregate_key='legacy'")))
	jwrWant(t, payload, `"OPEN_TIMEOUT"`, "status")
}

// The per-row transaction re-reads the state: a row another writer moved,
// or one that is gone, is left as it is with no emit.
func TestStregaReconciliationCAS(t *testing.T) {
	b := observeRig(t, vae{"expectation_id": "'row'"}.sql())
	rows, err := queryZones(context.Background(), b.db, "SELECT * FROM valve_actuation_expectations")
	if err != nil || len(rows) != 1 {
		t.Fatal(rows, err)
	}
	if err := b.reconcileStregaRow(context.Background(), rows[0], "OBSERVED_RUNNING", "STALE_OPEN_OBSERVED"); err != nil {
		t.Fatal(err)
	}
	membershipRead(t, b, "SELECT reconciliation_state FROM valve_actuation_expectations", "PENDING_OBSERVATION")
	b.historyExec(t, "DELETE FROM valve_actuation_expectations")
	if err := b.reconcileStregaRow(context.Background(), rows[0], "PENDING_OBSERVATION", "STALE_NO_OBSERVATION"); err != nil {
		t.Fatal(err)
	}
	membershipRead(t, b, "SELECT count(*) FROM sync_outbox WHERE aggregate_type IN ('VALVE_RUNTIME','VALVE_ACTUATION')", "0")
}

// A failing row transaction ends the tick before target resolution, and the
// System Admin catch counts it; emit failures are only logged.
func TestStregaReconciliationFailures(t *testing.T) {
	b := observeRig(t, vae{"expectation_id": "'a'"}.sql(), vae{"expectation_id": "'b'"}.sql(),
		"UPDATE devices SET target_state='OPEN' WHERE deveui='"+membershipValve+"'",
		`CREATE TRIGGER fail_a BEFORE UPDATE OF reconciliation_state ON valve_actuation_expectations WHEN NEW.expectation_id='a' BEGIN SELECT RAISE(ABORT,'fixture'); END`)
	err := b.tick(context.Background(), "strega-reconciliation-tick")
	if err == nil || !strings.HasPrefix(err.Error(), "STREGA reconciliation failed: ") {
		t.Fatal(err)
	}
	if v := b.errorCounts.value(); v.Get("total").Num != 1 {
		t.Fatal(valveJSON(v))
	}
	membershipRead(t, b, "SELECT group_concat(reconciliation_state) FROM valve_actuation_expectations", "PENDING_OBSERVATION,PENDING_OBSERVATION")
	membershipRead(t, b, "SELECT target_state FROM devices WHERE deveui='"+membershipValve+"'", "OPEN")
	b.historyExec(t, "DROP TRIGGER fail_a")
	// Linked without a resolvable gateway: both emits refuse, the rows move.
	b.historyExec(t, "UPDATE sync_link_state SET gateway_device_eui=NULL")
	b.historyExec(t, "UPDATE devices SET gateway_device_eui=NULL")
	observeTick(t, b, "strega-reconciliation-tick")
	membershipRead(t, b, "SELECT group_concat(reconciliation_state) FROM valve_actuation_expectations", "STALE_NO_OBSERVATION,STALE_NO_OBSERVATION")
	membershipRead(t, b, "SELECT count(*) FROM sync_outbox WHERE aggregate_type IN ('VALVE_RUNTIME','VALVE_ACTUATION')", "0")
	membershipRead(t, b, "SELECT target_state FROM devices WHERE deveui='"+membershipValve+"'", "CLOSED")
}

// #601 target resolution: every STREGA valve left OPEN without a live
// actuation is CLOSED with its sync_version bumped; a failing valve is
// logged and the next one still runs.
func TestStregaReconciliationTargets(t *testing.T) {
	second, third := "A840410000000006", "A840410000000007"
	b := observeRig(t,
		`INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,gateway_device_eui,target_state,created_at,updated_at) VALUES
			('`+second+`','Second','STREGA_VALVE',1,11,'0016C001F1000001','OPEN','2026-01-01','2026-01-01'),
			('`+third+`','Third','STREGA_VALVE',1,11,'0016C001F1000001','OPEN','2026-01-01','2026-01-01')`,
		"UPDATE devices SET target_state='OPEN' WHERE deveui='"+membershipValve+"'",
		vae{"expectation_id": "'live'", "device_eui": "'" + third + "'", "expected_close_at": "'2999-01-01T00:00:00.000Z'"}.sql(),
		`CREATE TRIGGER fail_first BEFORE UPDATE OF target_state ON devices WHEN NEW.deveui='`+membershipValve+`' BEGIN SELECT RAISE(ABORT,'fixture'); END`)
	first := jwrDB(t, b, "SELECT sync_version FROM devices WHERE deveui='"+membershipValve+"'")
	observeTick(t, b, "strega-reconciliation-tick")
	membershipRead(t, b, "SELECT group_concat(deveui||':'||target_state) FROM (SELECT * FROM devices WHERE type_id='STREGA_VALVE' ORDER BY deveui)",
		membershipValve+":OPEN,"+second+":CLOSED,"+third+":OPEN")
	membershipRead(t, b, "SELECT sync_version FROM devices WHERE deveui='"+membershipValve+"'", first)
	membershipRead(t, b, "SELECT group_concat(deveui||':'||sync_version) FROM (SELECT * FROM devices WHERE deveui IN ('"+second+"','"+third+"') ORDER BY deveui)",
		second+":2,"+third+":1")
}
