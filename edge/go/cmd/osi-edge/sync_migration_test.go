package main

import (
	"osi-edge/internal/jsvalue"
	"strings"
	"testing"
)

const migrationZone = "A840410000000011"
const migrationDevice = "A840410000000022"
const migrationPair = `["A840410000000011","A840410000000022"]`
const migrationZoneRead = "SELECT gateway_device_eui FROM irrigation_zones WHERE id=1"
const migrationDeviceRead = "SELECT gateway_device_eui FROM devices WHERE deveui='A840410000000001'"

func forceMigrationRig(t *testing.T) *cycleRig {
	t.Helper()
	h, _ := unlinkFixture(t)
	historyRun(t, h.b,
		`UPDATE irrigation_zones SET gateway_device_eui='A840410000000011' WHERE id=1`,
		`INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,gateway_device_eui,created_at,updated_at) VALUES('A840410000000001','sensor','DRAGINO_LSN50',1,1,'A840410000000022','a','a')`,
		`INSERT INTO gateway_locations(gateway_device_eui,latitude,sync_version,updated_at) VALUES('A840410000000011',11,3,'b'),('A840410000000022',22,4,'c'),('`+jwrTestGateway+`',33,5,'a'),('A840410000000044',44,6,'z')`,
		"DELETE FROM sync_outbox")
	return h
}

func (h *cycleRig) prepareForce(prior jsvalue.Value) forcePreparation {
	h.t.Helper()
	m, err := h.b.forcePreflight(h.t.Context(), prior)
	if err != nil {
		h.t.Fatal(err)
	}
	return m
}

func TestSyncForceMigrationGuard(t *testing.T) {
	h := forceMigrationRig(t)
	a := h.b.accountChanges
	h.b.accountChanges = nil
	if _, err := h.b.forcePreflight(t.Context(), jsvalue.Value{}); err == nil {
		t.Fatal("missing adapter")
	}
	h.b.accountChanges = a
	f := a.io.(*unlinkRecorder)
	check := func(want string) {
		t.Helper()
		m, err := h.b.forcePreflight(t.Context(), jsvalue.Value{})
		guard, ok := err.(*accountChangeError)
		if !ok || guard.status != 503 || guard.reason != "gateway-identity" || !strings.Contains(guard.Error(), want) {
			t.Fatalf("wanted %q, got %v", want, err)
		}
		jwrWant(t, m.state, "503", "lastError", "statusCode")
		jwrWant(t, m.state, `"gateway-identity"`, "lastError", "source")
	}
	a.active.Store(true)
	check("being applied")
	a.active.Store(false)
	f.journal = &accountJournal{}
	check("being applied")
	f.journal = nil
	f.queued = true
	t.Setenv("DEVICE_EUI", "")
	check("being applied")
	f.queued = false
	check("not configured")
	t.Setenv("DEVICE_EUI", jwrTestGateway)
	t.Setenv("DEVICE_EUI_CONFIDENCE", "")
	check("not ready")
	h.check(migrationZoneRead, migrationZone)
	h.check("SELECT count(*) FROM sync_outbox", "0")
}

func TestSyncForceMigrationMove(t *testing.T) {
	h := forceMigrationRig(t)
	m := h.prepareForce(jsvalue.Value{})
	if !m.migrated || m.installation != grantAdmin {
		t.Fatal("migration missing")
	}
	jwrWant(t, m.state, migrationPair, "gatewayMigrationPreviousGatewayDeviceEuis")
	jwrWant(t, m.state, `"migrated"`, "gatewayMigrationLastResult", "status")
	jwrWant(t, m.state, `"force-sync"`, "gatewayMigrationLastResult", "trigger")
	jwrWant(t, m.state, "true", "gatewayMigrationPaused")
	jwrWant(t, m.identity, "true", "migrationPendingBootstrap")
	h.check(migrationZoneRead, jwrTestGateway)
	h.check(migrationDeviceRead, jwrTestGateway)
	h.check("SELECT count(*) FROM gateway_locations", "2")
	h.check("SELECT count(*) FROM gateway_locations WHERE latitude=22 AND longitude IS NULL AND updated_at='c' AND sync_version=4 AND gateway_device_eui='"+jwrTestGateway+"'", "1")
	h.check("SELECT count(*) FROM gateway_locations WHERE latitude=44", "1")
	h.check("SELECT group_concat(op) FROM (SELECT op FROM sync_outbox ORDER BY op)", "GATEWAY_LOCATION_UPSERTED,ZONE_UPSERTED")
	h.check("SELECT count(*) FROM sync_outbox WHERE gateway_device_eui='"+jwrTestGateway+"'", "2")
	jwrWant(t, h.state(), migrationPair, "installationIdentity", "previousGatewayDeviceEuis")
}

func TestSyncForceMigrationPayload(t *testing.T) {
	h := forceMigrationRig(t)
	historyRun(t, h.b, cycleInsert+`('nested','GATEWAY_LOCATION','a840410000000022','UPSERT','{"gateway_device_eui":"A840410000000011","list":[{"gatewayDeviceEui":"a8:40:41:00:00:00:00:22","other":"A840410000000011"}],"n":1.0}',8,'a'),
 ('plain','DEVICE','A840410000000011','UPSERT','{"gatewayDeviceEui":"other","gateway_device_eui":null}',2,'b')`,
		`UPDATE sync_outbox SET gateway_device_eui='A840410000000011',retry_count=2`)
	h.prepareForce(jsvalue.Value{})
	h.check("SELECT payload_json FROM sync_outbox WHERE event_uuid='nested'", `{"gateway_device_eui":"`+jwrTestGateway+`","list":[{"gatewayDeviceEui":"`+jwrTestGateway+`","other":"A840410000000011"}],"n":1}`)
	h.check("SELECT aggregate_key FROM sync_outbox WHERE event_uuid='nested' AND retry_count=2 AND sync_version=8", jwrTestGateway)
	h.check("SELECT aggregate_key FROM sync_outbox WHERE event_uuid='plain' AND gateway_device_eui='"+jwrTestGateway+"'", migrationZone)
	h.check("SELECT payload_json FROM sync_outbox WHERE event_uuid='plain'", `{"gatewayDeviceEui":"other","gateway_device_eui":null,"sdi12_channel_layout_json":null}`)
}

func TestSyncForceMigrationExclusions(t *testing.T) {
	h := forceMigrationRig(t)
	h.seed("delivered rejected unrelated")
	historyRun(t, h.b, `UPDATE sync_outbox SET payload_json='bad',gateway_device_eui=CASE WHEN event_uuid='unrelated' THEN 'A840410000000044' ELSE 'A840410000000011' END,
 delivered_at=CASE WHEN event_uuid='delivered' THEN 'a' END,rejected_at=CASE WHEN event_uuid='rejected' THEN 'a' END`,
		jwrZone(2, jwrZoneB, "deleted"),
		`UPDATE irrigation_zones SET deleted_at='a',gateway_device_eui='A840410000000011' WHERE id=2`,
		`UPDATE devices SET deleted_at='a'`)
	m := h.prepareForce(jsvalue.Value{})
	jwrWant(t, m.state, `["A840410000000011"]`, "gatewayMigrationPreviousGatewayDeviceEuis")
	h.check("SELECT gateway_device_eui FROM irrigation_zones WHERE id=2", migrationZone)
	h.check(migrationDeviceRead, migrationDevice)
	h.check("SELECT count(*) FROM sync_outbox WHERE payload_json='bad' AND gateway_device_eui IN ('A840410000000011','A840410000000044')", "3")
}

func TestSyncForceMigrationCandidates(t *testing.T) {
	h := forceMigrationRig(t)
	historyRun(t, h.b, "UPDATE irrigation_zones SET gateway_device_eui='invalid'", "UPDATE devices SET gateway_device_eui='invalid'", "DELETE FROM sync_outbox")
	prior := jsvalue.Obj(jsvalue.Property("gatewayMigrationPaused", jsvalue.Bool(true)), jsvalue.Property("gatewayMigrationPendingBootstrap", jsvalue.Bool(true)))
	m := h.prepareForce(prior)
	jwrWant(t, m.state, `["invalid"]`, "gatewayMigrationRejectedCandidates")
	jwrWant(t, m.state, "false", "gatewayMigrationPendingBootstrap")
	jwrWant(t, m.state, "false", "gatewayMigrationPaused")
	jwrWant(t, prior, "true", "gatewayMigrationPaused")
	jwrWant(t, m.state.Get("gatewayMigrationCandidateSources").List[2], `[]`, "accepted")
	h.check("SELECT count(*) FROM gateway_locations", "4")
	h.check("SELECT count(*) FROM sync_outbox", "0")
}

func TestSyncForceMigrationLiteral(t *testing.T) {
	h := forceMigrationRig(t)
	historyRun(t, h.b, "UPDATE irrigation_zones SET gateway_device_eui='a840410000000011'", "UPDATE devices SET gateway_device_eui='a84041000022'")
	m := h.prepareForce(jsvalue.Value{})
	jwrWant(t, m.identity, `["A840410000000011","A84041FFFE000022"]`, "previousGatewayDeviceEuis")
	h.check(migrationZoneRead, "a840410000000011")
	h.check(migrationDeviceRead, "a84041000022")
}

func TestSyncForceMigrationRetry(t *testing.T) {
	h := forceMigrationRig(t)
	m := h.prepareForce(jsvalue.Value{})
	h.b.historyExec(t, `CREATE TRIGGER no_repeat BEFORE DELETE ON gateway_locations BEGIN SELECT RAISE(ABORT,'repeated'); END`)
	historyRun(t, h.b, "UPDATE irrigation_zones SET gateway_device_eui='A840410000000077'", "DELETE FROM sync_outbox")
	replay := h.prepareForce(m.state)
	if replay.migrated {
		t.Fatal("replayed structural migration")
	}
	jwrWant(t, replay.state, "true", "gatewayMigrationPaused")
	jwrWant(t, replay.identity, migrationPair, "previousGatewayDeviceEuis")
	h.check(migrationZoneRead, "A840410000000077")
	h.check("SELECT count(*) FROM sync_outbox", "0")
	h.b.historyExec(t, "DROP TRIGGER no_repeat")
	t.Setenv("DEVICE_EUI", "A840410000000055")
	changed := h.prepareForce(replay.state)
	if !changed.migrated {
		t.Fatal("new target reused stale pause")
	}
	h.check(migrationZoneRead, "A840410000000055")
}

func TestSyncForceMigrationRollback(t *testing.T) {
	for _, bad := range []string{"bad", "[]", "null"} {
		h := forceMigrationRig(t)
		h.seed("first corrupt")
		historyRun(t, h.b, `UPDATE sync_outbox SET gateway_device_eui='A840410000000011',occurred_at=event_uuid,payload_json=CASE WHEN event_uuid='first' THEN '{"gatewayDeviceEui":"A840410000000011"}' ELSE '`+bad+`' END`, "UPDATE sync_outbox SET occurred_at='a' WHERE event_uuid='first'")
		prior := jsvalue.Obj(jsvalue.Property("lastError", jsvalue.Obj(jsvalue.Property("statusCode", jsvalue.Num(503)))))
		m, err := h.b.forcePreflight(t.Context(), prior)
		if _, guard := err.(*accountChangeError); guard || err == nil || !strings.Contains(err.Error(), "corrupt") {
			t.Fatal(err)
		}
		jwrWant(t, m.state, "true", "gatewayMigrationPaused")
		jwrWant(t, m.state, "false", "gatewayMigrationInProgress")
		jwrWant(t, m.state, `"failed"`, "gatewayMigrationLastResult", "status")
		h.check(migrationZoneRead, migrationZone)
		h.check(migrationDeviceRead, migrationDevice)
		h.check("SELECT count(*) FROM gateway_locations", "4")
		h.check("SELECT count(*) FROM sync_outbox", "2")
		h.check("SELECT gateway_device_eui FROM sync_outbox WHERE event_uuid='first'", migrationZone)
		h.check("SELECT previous_gateway_device_euis_json FROM installation_identity", "[]")
		h.b.historyExec(t, "DELETE FROM sync_outbox WHERE event_uuid='corrupt'")
		if !h.prepareForce(m.state).migrated {
			t.Fatal("failed migration did not retry")
		}
	}
}

func TestSyncForceMigrationHistory(t *testing.T) {
	h := forceMigrationRig(t)
	h.b.historyExec(t, `UPDATE installation_identity SET current_gateway_device_eui='A840410000000077',previous_gateway_device_euis_json='["a840410000000099","A840410000000011","bad","`+jwrTestGateway+`"]'`)
	m := h.prepareForce(jsvalue.Value{})
	jwrWant(t, m.identity, `["A840410000000099","A840410000000011","A840410000000022","A840410000000077"]`, "previousGatewayDeviceEuis")
	h.b.historyExec(t, "DELETE FROM installation_identity")
	fresh := h.prepareForce(m.state)
	if len(fresh.installation) != 36 || fresh.installation == grantAdmin {
		t.Fatal("installation not created")
	}
	jwrWant(t, fresh.identity, migrationPair, "previousGatewayDeviceEuis")
	h.check("SELECT recovery_state FROM installation_identity", "ACTIVE")
}

func TestSyncForceMigrationCommitBoundary(t *testing.T) {
	h := forceMigrationRig(t)
	h.b.historyExec(t, `CREATE TRIGGER fail_history BEFORE UPDATE ON installation_identity BEGIN SELECT RAISE(ABORT,'history'); END`)
	m, err := h.b.forcePreflight(t.Context(), jsvalue.Value{})
	if err == nil || !m.migrated {
		t.Fatal("lost structural commit")
	}
	h.check(migrationZoneRead, jwrTestGateway)
	h.check("SELECT previous_gateway_device_euis_json FROM installation_identity", "[]")
	jwrWant(t, m.state, "true", "gatewayMigrationPendingBootstrap")
	h.b.historyExec(t, "DROP TRIGGER fail_history")
	replay := h.prepareForce(m.state)
	if replay.migrated {
		t.Fatal("duplicate commit")
	}
	h.check("SELECT previous_gateway_device_euis_json FROM installation_identity", migrationPair)
	h.check("SELECT count(*) FROM sync_outbox", "2")
}
