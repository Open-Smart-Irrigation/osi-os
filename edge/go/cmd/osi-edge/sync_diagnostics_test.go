package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	diagLink  = "/api/account-link/status"
	diagState = "/api/sync/state"
)

func diagnosticFixture(t *testing.T) grantFixture {
	t.Helper()
	t.Setenv("OSI_EDGE_DATA_ROOT", t.TempDir())
	g := aaFixture(t)
	for _, key := range []string{"DEVICE_EUI", "DEVICE_EUI_SOURCE", "DEVICE_EUI_CONFIDENCE", "DEVICE_EUI_LAST_VERIFIED_AT", "LINK_GATEWAY_DEVICE_EUI"} {
		t.Setenv(key, "")
	}
	g.b.historyExec(t, "UPDATE scoped_access_emit SET enabled=0 WHERE id=1")
	return g
}

func diagnosticReadOnly(t *testing.T, g grantFixture) {
	t.Helper()
	g.b.historyExec(t, "PRAGMA query_only=ON")
	before := jwrDB(t, g.b, "SELECT total_changes()")
	t.Cleanup(func() {
		if jwrDB(t, g.b, "PRAGMA query_only") != "1" || jwrDB(t, g.b, "SELECT total_changes()") != before {
			t.Error("diagnostics changed the database or disabled query_only")
		}
	})
}

func TestSyncDiagnosticsEmpty(t *testing.T) {
	g := diagnosticFixture(t)
	diagnosticReadOnly(t, g)
	jwrWant(t, g.request(t, "GET", diagLink, g.admin, "", 200), `{"linked":false,"serverUsername":null,"linkedAt":null,"serverUrl":null,"linkedAuthPackageValid":false,"linkedAuthRepairRequired":false,"linkedAuthSyncStatus":null,"offlineVerifierVersion":0,"lastAuthSyncAt":null,"lastAuthSyncError":null,"gatewayLinked":false,"canUnlink":true}`)
	const counts = `{"radio_uplinks":0,"device_data":0,"chameleon_readings":0,"dendrometer_readings":0,"dendrometer_daily":0,"zone_daily_environment":0,"zone_daily_recommendations":0,"irrigation_events":0,"valve_actuation_expectations":0,"tensiomark_observations":0}`
	s := g.b.db.syncStartupHealth
	want := `{"historyRepairPendingByTable":` + counts + `,"historyRepairUnresolvedByTable":` + counts +
		`,"pendingOutboxCount":0,"pendingOutboxOldestAt":null,"pendingOutboxNewestAt":null,"rejectedOutboxCount":0,"rejectedLast24h":0,"lastRejection":null,"lastBootstrapSuccessAt":null,"lastMirroredEventAt":null` +
		`,"lastOutboxDeliverySuccessAt":null,"lastOutboxBatchCount":0,"lastPendingCommandPollSuccessAt":null,"lastPendingCommandCount":0,"lastError":null` +
		`,"gatewayIdentity":{"currentEui":null,"restartPending":false,"source":null,"confidence":null,"lastVerifiedAt":null,"linkGatewayDeviceEui":null,"migrationPending":false,"migrationInProgress":false,"migrationPaused":false,"previousGatewayDeviceEuis":[],"lastMigratedFrom":null,"lastMigratedTo":null,"lastMigrationResult":null}` +
		`,"installationIdentity":{"installationUuid":null,"currentGatewayDeviceEui":null,"previousGatewayDeviceEuis":[],"recoveryState":"BLOCKED","recoveryOperationUuid":null,"restoreStartedAt":null,"reconciledAt":null}` +
		`,"linkedAuthPackageValid":false,"linkedAuthRepairRequired":false,"linkedAuthStatus":{"linked":false,"serverUsername":null,"offlineVerifierVersion":0,"packageValid":false,"repairRequired":false,"syncStatus":null,"lastAuthSyncAt":null,"lastAuthSyncError":null}` +
		`,"migrationCandidateSources":[],"rejectedMigrationCandidates":[],` +
		fmt.Sprintf(`"dbHealth":{"dbPath":%q,"initializedAt":%q,"lastPragmaAt":%q,"journalMode":"wal","synchronous":1,"quickCheck":"ok","quickCheckDetail":[],"lastError":null},"updatedAt":null}`, s.DBPath, s.InitializedAt, s.LastPragmaAt)
	jwrWant(t, g.request(t, "GET", diagState, g.admin, "", 200), want)
}

func TestAccountLinkDiagnosticsStale(t *testing.T) {
	g := diagnosticFixture(t)
	historyRun(t, g.b, `INSERT INTO sync_link_state(peer_node,linked,updated_at) VALUES('cloud',1,'2025-01-01')`,
		`UPDATE users SET auth_mode='server',server_username='remote',server_url='https://example.invalid',server_linked_at='2024-01-01',
 server_sync_token='synthetic-expired',server_sync_token_expires_at=1,server_offline_verifier='synthetic-verifier',server_offline_verifier_version=2,
 last_auth_sync_at='2025-01-01',last_auth_sync_status='stale',last_auth_sync_error='upstream unavailable' WHERE id=1`)
	diagnosticReadOnly(t, g)
	jwrWant(t, g.request(t, "GET", diagLink, g.admin, "", 200), `{"linked":true,"serverUsername":"remote","linkedAt":"2024-01-01","serverUrl":"https://example.invalid","linkedAuthPackageValid":true,"linkedAuthRepairRequired":false,"linkedAuthSyncStatus":"stale","offlineVerifierVersion":2,"lastAuthSyncAt":"2025-01-01","lastAuthSyncError":"upstream unavailable","gatewayLinked":true,"canUnlink":true}`)
	jwrWant(t, g.request(t, "GET", diagState, g.admin, "", 200), `{"linked":true,"serverUsername":"remote","offlineVerifierVersion":2,"packageValid":true,"repairRequired":false,"syncStatus":"stale","lastAuthSyncAt":"2025-01-01","lastAuthSyncError":"upstream unavailable"}`, "linkedAuthStatus")
	t.Setenv("OSI_SCOPED_ACCESS", "0")
	local := g.request(t, "GET", diagLink, g.collab, "", 200)
	jwrWant(t, local, "true", "gatewayLinked")
	jwrWant(t, local, "false", "linked")
	jwrWant(t, local, "null", "serverUsername")
	jwrWant(t, local, "false", "canUnlink")
}

func TestAccountLinkDiagnosticsRepair(t *testing.T) {
	g := diagnosticFixture(t)
	g.b.historyExec(t, `UPDATE users SET auth_mode='server',server_offline_verifier_version=1,server_offline_verifier='  ',last_auth_sync_status='ok' WHERE id=1`)
	for _, path := range []string{diagLink, diagState} {
		r := g.request(t, "GET", path, g.admin, "", 200)
		jwrWant(t, r, "true", "linkedAuthRepairRequired")
		jwrWant(t, r, "false", "linkedAuthPackageValid")
		if path == diagLink {
			jwrWant(t, r, `"repair_required"`, "linkedAuthSyncStatus")
		} else {
			jwrWant(t, r, `"repair_required"`, "linkedAuthStatus", "syncStatus")
		}
	}
	g.b.historyExec(t, "UPDATE users SET server_offline_verifier=char(9) WHERE id=1")
	diagnosticReadOnly(t, g)
	// SQLite TRIM removes spaces only on the account route.
	jwrWant(t, g.request(t, "GET", diagLink, g.admin, "", 200), "true", "linkedAuthPackageValid")
	jwrWant(t, g.request(t, "GET", diagState, g.admin, "", 200), "false", "linkedAuthPackageValid")
}

func TestSyncDiagnosticsAuthorization(t *testing.T) {
	g := diagnosticFixture(t)
	for _, path := range []string{diagLink, diagState} {
		g.request(t, "GET", path, "", "", 401)
		g.request(t, "GET", path, "Bearer malformed", "", 401)
		want := `{"message":"Forbidden"}`
		if path == diagLink {
			want = `{"message":"insufficient role"}`
		}
		jwrWant(t, g.request(t, "GET", path, g.collab, "", 403), want)
	}
	g.b.historyExec(t, "UPDATE users SET role='researcher',auth_mode='server',server_url='https://example.invalid' WHERE id=1")
	for _, path := range []string{diagLink, diagState} {
		g.request(t, "GET", path, g.admin, "", 403)
	}
	t.Setenv("OSI_SCOPED_ACCESS", "0")
	jwrWant(t, g.request(t, "GET", diagLink, g.admin, "", 200), "true", "canUnlink")
	g.b.historyExec(t, "UPDATE users SET role='viewer' WHERE id=1")
	jwrWant(t, g.request(t, "GET", diagLink, g.admin, "", 200), "false", "canUnlink")
	g.request(t, "GET", diagState, g.admin, "", 200)
	g.b.historyExec(t, "UPDATE users SET disabled_at='2026-01-01' WHERE id=1")
	diagnosticReadOnly(t, g)
	for _, mode := range []string{"0", "1"} {
		t.Setenv("OSI_SCOPED_ACCESS", mode)
		for _, path := range []string{diagLink, diagState} {
			g.request(t, "GET", path, g.admin, "", 401)
			g.request(t, "GET", path, "", "", 401)
		}
	}
}

func TestSyncDiagnosticsBacklog(t *testing.T) {
	g := diagnosticFixture(t)
	historyRun(t, g.b, `INSERT INTO sync_cursor(peer_node,last_event_at,last_full_backfill_at) VALUES('cloud','b','a'),('other','x','y')`,
		`INSERT INTO sync_outbox(event_uuid,aggregate_type,aggregate_key,op,payload_json,occurred_at,delivered_at,rejected_at,rejection_reason) VALUES
 ('a','s','1','A','{}','01',NULL,NULL,NULL),('b','s','1','B','{}','04',NULL,NULL,NULL),
 ('c','s','1','C','{}','05','06',NULL,NULL),('d','s','1','D','{}','03',NULL,'2000-01-01','old'),
 ('e','s','1','E','{}','02',NULL,'2099-01-01','unsupported')`,
		`INSERT INTO sync_history_dirty_keys(peer_node,table_name,row_key,change_kind,changed_at) VALUES
 ('cloud','device_data','1','repair','a'),('cloud','device_data','2','correction','b'),('other','device_data','3','repair','c')`,
		`INSERT INTO sync_history_quarantine(peer_node,table_name,history_key,reason,first_seen_at,last_seen_at) VALUES
 ('cloud','radio_uplinks','1','manifest_repair_exhausted','a','b'),('cloud','radio_uplinks','2','other','a','b')`)
	diagnosticReadOnly(t, g)
	r := g.request(t, "GET", diagState, g.admin, "", 200)
	for key, want := range map[string]string{"pendingOutboxCount": "2", "pendingOutboxOldestAt": `"01"`, "pendingOutboxNewestAt": `"04"`, "rejectedOutboxCount": "2", "rejectedLast24h": "1", "lastRejection": `{"at":"2099-01-01","op":"E","reason":"unsupported"}`, "lastBootstrapSuccessAt": `"a"`, "lastMirroredEventAt": `"b"`} {
		jwrWant(t, r, want, key)
	}
	jwrWant(t, r, "1", "historyRepairPendingByTable", "device_data")
	jwrWant(t, r, "1", "historyRepairUnresolvedByTable", "radio_uplinks")
}

func TestSyncDiagnosticsIdentity(t *testing.T) {
	g := diagnosticFixture(t)
	t.Setenv("DEVICE_EUI", "00:16:c0:00:00:01")
	t.Setenv("DEVICE_EUI_SOURCE", " concentratord ")
	t.Setenv("DEVICE_EUI_CONFIDENCE", " Authoritative ")
	t.Setenv("DEVICE_EUI_LAST_VERIFIED_AT", " 2026-01-01 ")
	t.Setenv("LINK_GATEWAY_DEVICE_EUI", "0101010101010101")
	g.b.historyExec(t, `INSERT INTO installation_identity(singleton_id,installation_uuid,current_gateway_device_eui,previous_gateway_device_euis_json,created_at,updated_at)
 VALUES(1,'`+grantAdmin+`','0016C001F1000001','["0016C0FFFE000001"]','a','b')`)
	diagnosticReadOnly(t, g)
	r := g.request(t, "GET", diagState, g.admin, "", 200)
	jwrWant(t, r, `{"currentEui":"0016C0FFFE000001","restartPending":false,"source":"concentratord","confidence":"authoritative","lastVerifiedAt":"2026-01-01","linkGatewayDeviceEui":null,"migrationPending":false,"migrationInProgress":false,"migrationPaused":false,"previousGatewayDeviceEuis":[],"lastMigratedFrom":null,"lastMigratedTo":null,"lastMigrationResult":null}`, "gatewayIdentity")
	jwrWant(t, r, `{"installationUuid":"`+grantAdmin+`","currentGatewayDeviceEui":"0016C001F1000001","previousGatewayDeviceEuis":["0016C0FFFE000001"],"recoveryState":"ACTIVE","recoveryOperationUuid":null,"restoreStartedAt":null,"reconciledAt":null}`, "installationIdentity")
	for _, path := range []string{statsRestartPath, "/var/run/osi-node-red-restart-requests/account_unlink-test.json", "/data/db/osi-account-link-config.json"} {
		t.Setenv("OSI_EDGE_DATA_ROOT", t.TempDir())
		name := imagePath(path)
		if err := os.MkdirAll(filepath.Dir(name), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, []byte("synthetic marker"), 0600); err != nil {
			t.Fatal(err)
		}
		jwrWant(t, g.request(t, "GET", diagState, g.admin, "", 200), "true", "gatewayIdentity", "restartPending")
		if data, err := os.ReadFile(name); err != nil || string(data) != "synthetic marker" {
			t.Fatal("marker changed")
		}
	}
}

func TestSyncDiagnosticsRedaction(t *testing.T) {
	g := diagnosticFixture(t)
	historyRun(t, g.b, `UPDATE users SET auth_mode='server',server_sync_token='opaque-synthetic',server_offline_verifier='verifier-synthetic',
 server_password_hash='hash-synthetic',server_url='https://guest:pass-synthetic@example.invalid/base?key=query-synthetic#fragment-synthetic',
 last_auth_sync_error='Bearer header-synthetic' WHERE id=1`,
		`INSERT INTO sync_outbox(event_uuid,aggregate_type,aggregate_key,op,payload_json,occurred_at,rejected_at,rejection_reason)
 VALUES('a','s','1','A','{"key":"payload-synthetic"}','a','b','remote repeated opaque-synthetic')`)
	diagnosticReadOnly(t, g)
	for _, path := range []string{diagLink, diagState} {
		r := g.request(t, "GET", path, g.admin, "", 200)
		raw := jwrJSON(t, r)
		for _, s := range []string{"-synthetic", "synthetic-unused", "server_sync_token", g.admin, historyTestSecret} {
			if strings.Contains(raw, s) {
				t.Fatal("unexpected credential or payload in diagnostics")
			}
		}
		if path == diagLink {
			jwrWant(t, r, `"https://example.invalid/base"`, "serverUrl")
			jwrWant(t, r, `"[redacted]"`, "lastAuthSyncError")
		} else {
			jwrWant(t, r, `"[redacted]"`, "linkedAuthStatus", "lastAuthSyncError")
			jwrWant(t, r, `"[redacted]"`, "lastRejection", "reason")
		}
	}
}

func TestSyncDiagnosticsNoSecretCreation(t *testing.T) {
	g := diagnosticFixture(t)
	t.Setenv("AUTH_TOKEN_SECRET", "")
	diagnosticReadOnly(t, g)
	for _, path := range []string{diagLink, diagState} {
		g.request(t, "GET", path, g.admin, "", 500)
	}
	for _, path := range authSecretPaths() {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatal("unexpected secret file", path)
		}
	}
}

func TestSyncDiagnosticsMissingUsername(t *testing.T) {
	g := diagnosticFixture(t)
	diagnosticReadOnly(t, g)
	renamed := historySessionToken(t, 1, "old-name")
	for _, path := range []string{diagLink, diagState} {
		g.request(t, "GET", path, renamed, "", 401)
	}
	t.Setenv("OSI_SCOPED_ACCESS", "0")
	jwrWant(t, g.request(t, "GET", diagLink, renamed, "", 401), `{"message":"User not found"}`)
	jwrWant(t, g.request(t, "GET", diagState, renamed, "", 200), "false", "linkedAuthStatus", "linked")
}
