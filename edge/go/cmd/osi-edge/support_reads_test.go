package main

import (
	"strings"
	"testing"
	"time"

	"osi-edge/internal/jsvalue"
)

const supportAt = "2026-01-02T03:04:05.123Z"

func supportFixture(t *testing.T) grantFixture {
	t.Helper()
	g := newGrantFixture(t, "zone")
	g.b.supportReads = &supportRuntime{now: func() time.Time { return time.Date(2026, 1, 2, 3, 4, 5, 123456789, time.UTC) }}
	return g
}

func supportGET(t *testing.T, g grantFixture, path, token string, status int) jsvalue.Value {
	t.Helper()
	before := historyPreferenceChangeCount(t, g.b)
	outbox := jwrDB(t, g.b, "SELECT count(*) FROM sync_outbox")
	w := historyPreferenceRequest(g.b, "GET", path, token, "", "")
	if w.Code != status {
		t.Fatalf("%s = %d %s, want %d", path, w.Code, w.Body, status)
	}
	if historyPreferenceChangeCount(t, g.b) != before || jwrDB(t, g.b, "SELECT count(*) FROM sync_outbox") != outbox {
		t.Fatal("support GET wrote rows")
	}
	if status == 200 && (w.Header().Get("Access-Control-Allow-Origin") != "*" || w.Header().Get("Access-Control-Allow-Methods") != "GET,POST,OPTIONS" || w.Header().Get("Access-Control-Allow-Headers") != "Content-Type,Authorization") {
		t.Fatal(w.Header())
	}
	return jwoTestParse(t, w.Body.String())
}

func TestSupportReadOptIn(t *testing.T) {
	g := newGrantFixture(t, "zone")
	for _, rt := range []*supportRuntime{nil, {}} {
		g.b.supportReads = rt
		for _, path := range []string{supportPath, supportPreviewPath} {
			if w := historyPreferenceRequest(g.b, "GET", path, g.admin, "", ""); w.Code != 404 {
				t.Fatal(w.Code)
			}
		}
		if rt == nil {
			if w := historyPreferenceRequest(g.b, "OPTIONS", supportPath, "", "", ""); w.Code != 404 {
				t.Fatal(w.Code)
			}
		}
	}
	g.b.supportReads = &supportRuntime{now: cfClock}
	for _, method := range []string{"POST", "PUT", "DELETE", "HEAD"} {
		if w := historyPreferenceRequest(g.b, method, supportPath, g.admin, "", ""); w.Code != 404 {
			t.Fatal(w.Code)
		}
	}
	for path, allow := range map[string]string{supportPath: "GET,HEAD,POST", supportPreviewPath: "GET,HEAD"} {
		wantAllow(t, historyPreferenceRequest(g.b, "OPTIONS", path, "", "", ""), allow)
	}
	jwrWant(t, supportGET(t, g, supportPath, g.admin, 200), "[]")
}

func TestSupportReadSession(t *testing.T) {
	g := supportFixture(t)
	wrong := historySessionToken(t, 1, "other")
	for _, mode := range []string{"0", "1"} {
		t.Setenv("OSI_SCOPED_ACCESS", mode)
		for _, path := range []string{supportPath, supportPreviewPath} {
			jwrWant(t, supportGET(t, g, path, "", 401), `{"error":"Unauthorized"}`)
			jwrWant(t, supportGET(t, g, path, "Bearer bad", 401), `{"error":"Invalid token"}`)
			supportGET(t, g, path, historySignedToken(`{"userId":1,"username":"farmer","exp":1}`), 401)
			if mode == "0" {
				supportGET(t, g, path, g.collab, 200)
				jwrWant(t, supportGET(t, g, path, wrong, 401), `{"error":"User not found"}`)
			} else {
				jwrWant(t, supportGET(t, g, path, g.collab, 403), `{"error":"insufficient role"}`)
				jwrWant(t, supportGET(t, g, path, wrong, 401), `{"error":"Unauthorized"}`)
			}
		}
	}
	g.b.historyExec(t, "UPDATE users SET role='admin' WHERE id=2")
	supportGET(t, g, supportPreviewPath, g.collab, 200)
	g.b.historyExec(t, "UPDATE users SET role='viewer' WHERE id=2")
	supportGET(t, g, supportPreviewPath, g.collab, 403)
	g.b.historyExec(t, "UPDATE users SET disabled_at='2026-01-01' WHERE id=1")
	for _, path := range []string{supportPath, supportPreviewPath} {
		supportGET(t, g, path, g.admin, 401)
	}
}

func TestSupportReadList(t *testing.T) {
	g := supportFixture(t)
	historyRun(t, g.b, `WITH RECURSIVE seq(n) AS (VALUES(101) UNION ALL SELECT n-1 FROM seq WHERE n>1)
 INSERT INTO improvement_requests(request_uuid,user_id,type,title,description,area,severity,consent_public,created_at)
 SELECT printf('request-%03d',n),1,'bug','title','description','sync','idea',1,printf('stamp-%03d',n) FROM seq`,
		`INSERT INTO improvement_requests(request_uuid,user_id,type,title,description,area,severity,consent_public,created_at)
 VALUES('other',2,'feedback','private','another account','devices','idea',1,'zzz')`,
		`UPDATE improvement_requests SET local_status='',cloud_status='RELEASED',cloud_reason='',cloud_human_message='done',released_version='1.0',submitted_at='sent',updated_at='updated',description='  hello'||char(13)||char(10)||'token=example  ',contact_email='private@example.invalid',status_secret_hash='private',diagnostics_json='{"private":true}' WHERE request_uuid='request-101'`)
	rows := supportGET(t, g, supportPath, g.admin, 200)
	if len(rows.List) != 100 {
		t.Fatal(len(rows.List))
	}
	jwrWant(t, rows.List[0], `{"request_id":"request-101","request_uuid":"request-101","type":"bug","title":"title","description_preview":"hello\n[REDACTED]","area":"sync","severity":"idea","local_status":"QUEUED","cloud_status":"RELEASED","cloud_reason":null,"cloud_human_message":"done","released_version":"1.0","submitted_at":"sent","last_status_at":null,"updated_at":"updated"}`)
	jwrWant(t, rows.List[99], `"request-002"`, "request_id")
	t.Setenv("OSI_SCOPED_ACCESS", "0")
	other := supportGET(t, g, supportPath, g.collab, 200)
	if len(other.List) != 1 {
		t.Fatal(len(other.List))
	}
	jwrWant(t, other.List[0], `"other"`, "request_id")
}

func TestSupportReadRedaction(t *testing.T) {
	g := supportFixture(t)
	const insert = `INSERT INTO improvement_requests(request_uuid,user_id,type,title,description,area,severity,consent_public) VALUES('r',1,'feedback','title',?,'sync','idea',1)`
	if _, err := g.b.db.Exec(insert, strings.Repeat("a", 239)+"🌱end"); err != nil {
		t.Fatal(err)
	}
	rows := supportGET(t, g, supportPath, g.admin, 200)
	preview := rows.List[0].Get("description_preview")
	if len(preview.Text) != 240 || preview.Text[239] != 0xd83c {
		t.Fatal("expected UTF-16 slice through pair")
	}
	for _, text := range []string{"Bearer\u00a0abcdefgh", "eyJ0123456789.0123456789", "PWD = example", "user@example.invalid", strings.Repeat("f", 32), strings.Repeat("a", 16)} {
		jwrWant(t, supportText(jsvalue.Str(text), 240, false), `"[REDACTED]"`)
	}
}

func TestSupportReadPreview(t *testing.T) {
	g := supportFixture(t)
	historyRun(t, g.b, membershipRows, "UPDATE devices SET deleted_at='2026-01-01' WHERE name='Valve'")
	rt := g.b.supportReads
	rt.env = jwoTestParse(t, `{"BUILD_VERSION":" build ","DEVICE_EUI":"00:16:C0:00:00:01","DEVICE_EUI_SOURCE":" injected ","DEVICE_EUI_CONFIDENCE":"HIGH","DEVICE_EUI_LAST_VERIFIED_AT":"then","unused":"private"}`)
	rt.flow = jwoTestParse(t, `{"guiVersion":"v2","sync_state":{"syncLinked":true,"pendingCommandCount":0,"pending_command_count":"3","lastPendingCommandCount":2,"lastOutboxBatchCount":4,"lastOutboxRejectedCount":"bad","gatewayMigrationPaused":true,"gatewayMigrationPendingBootstrap":"true","lastError":{"source":"test","statusCode":"409","message":"secret=private","extra":"private"}}}`)
	result := supportGET(t, g, supportPreviewPath+"?route=token%3Dprivate&current_route=unused", g.admin, 200)
	data := result.Get("diagnostics")
	jwrWant(t, result, `"2026-01-02T03:04:05.123Z"`, "generated_at")
	jwrWant(t, data, `{"firmware_version":"build","fallback_version":"1.0.0"}`, "build")
	jwrWant(t, data, `{"version":"v2","current_route":"[REDACTED]"}`, "gui")
	jwrWant(t, data, `{"gateway_device_eui":"[REDACTED]","source":"injected","confidence":"HIGH","last_verified_at":"then"}`, "gateway_identity")
	jwrWant(t, data, `{"DRAGINO_LSN50":1,"KIWI_SENSOR":1,"SENSECAP_S2120":1}`, "devices", "counts_by_type_id")
	jwrWant(t, data, `{"linked":true,"pending_command_count":3,"pending_outbox_count":4,"last_outbox_delivery_success_at":null,"last_pending_command_poll_success_at":null,"last_pending_command_count":2,"last_outbox_batch_count":4,"last_outbox_rejected_count":null,"last_error":{"at":null,"source":"test","message":"[REDACTED]","status_code":409},"gateway_identity_confidence":null,"gateway_migration_paused":true,"gateway_migration_pending_bootstrap":false}`, "sync")
	if strings.Contains(jwrJSON(t, result), "private") {
		t.Fatal("unexpected private field")
	}
}

func TestSupportReadHealth(t *testing.T) {
	g := supportFixture(t)
	rt := g.b.supportReads
	p := jsvalue.Property
	rt.globals = jsvalue.Obj(p("edge_health", jsvalue.Obj(p("at", jsvalue.Num(float64(rt.now().UnixMilli()-180000))), p("sync_pending", jsvalue.Str("5")), p("sync_linked", jsvalue.Bool(false)))), p("error_counts", jwoTestParse(t, `{"total":2,"last":{"message":"user@example.invalid","unlisted":"hidden"}}`)))
	get := func() jsvalue.Value {
		return supportGET(t, g, supportPreviewPath+"?currentRoute="+strings.Repeat("g", 165), g.admin, 200).Get("diagnostics")
	}
	data := get()
	jwrWant(t, data, `"1.0.0"`, "build", "firmware_version")
	jwrWant(t, data, "null", "gateway_identity", "gateway_device_eui")
	if len(data.Get("gui").Get("current_route").Text) != 160 {
		t.Fatal("route bound")
	}
	jwrWant(t, data, `{"source":"edge_health","edge_health_fresh":false,"schema_sig":null,"sync_linked":false,"sync_pending":5,"sync_oldest_age_s":null,"sync_rejected":null,"sync_dirty_pending":null,"disk_free_pct":null,"cpu_temp_c":null,"mem_percent":null,"fan_available":null,"error_counts":{"total":2,"last":{"at":null,"src":null,"message":"[REDACTED]"}}}`, "health")
	rt.flow = jsvalue.Obj(p("gateway_health", jsvalue.Obj(p("at", jsvalue.Num(float64(rt.now().UnixMilli()-179999))), p("fan_available", jsvalue.Bool(true)), p("sync_linked", jsvalue.Num(1)))))
	health := get().Get("health")
	jwrWant(t, health, `"gateway_health"`, "source")
	jwrWant(t, health, "true", "edge_health_fresh")
	jwrWant(t, health, "true", "fan_available")
	jwrWant(t, health, "null", "sync_linked")
}

func TestSupportReadBytes(t *testing.T) {
	g := supportFixture(t)
	rt := g.b.supportReads
	rt.env = jwoTestParse(t, `{"GATEWAY_DEVICE_EUI":"0016C001F1000001"}`)
	result := supportGET(t, g, supportPreviewPath+"?route=caf%C3%A9", g.admin, 200)
	encoded := jwrJSON(t, result, "diagnostics")
	if !strings.Contains(encoded, "café") || strings.Count(encoded, "[REDACTED]") != 1 {
		t.Fatal(encoded)
	}
	if result.Get("diagnostics_json_bytes").Num != float64(len(encoded)+16-len("[REDACTED]")) {
		t.Fatal("must count pre-mask UTF-8 bytes")
	}
	const capped = `{"schema_version":1,"generated_at":"2026-01-02T03:04:05.123Z","truncated":true,"original_bytes":32768,"message":"diagnostics exceeded 32768 byte cap"}`
	for _, size := range []int{32767, 32768} {
		prefix := `{"generated_at":"` + supportAt + `","text":"`
		data := jwoTestParse(t, prefix+strings.Repeat("x", size-len(prefix)-2)+`"}`)
		want := size
		if size == 32768 {
			want = len(capped)
		}
		if got, err := supportBytes(data); err != nil || got != want {
			t.Fatalf("%d: %d %v", size, got, err)
		}
	}
}

func TestSupportReadCappedPreview(t *testing.T) {
	g := supportFixture(t)
	// A large synthetic snapshot exercises the route as well as the exact
	// threshold vectors. The preview still contains the sanitized fields.
	items := jsvalue.Arr()
	for i := 0; i < 21; i++ {
		items.List = append(items.List, jsvalue.Str(strings.Repeat("界", 241)))
	}
	versions := jsvalue.Obj()
	for _, key := range []string{"one", "two", "three"} {
		versions.Set(jsvalue.Property(key, items))
	}
	g.b.supportReads.flow = jsvalue.Obj(jsvalue.Property("guiVersion", versions))
	result := supportGET(t, g, supportPreviewPath, g.admin, 200)
	data := result.Get("diagnostics")
	list := data.Get("gui").Get("version").Get("one").List
	size := len(jwrJSON(t, data))
	if len(list) != 20 || len(list[0].Text) != 240 || size < 32768 || size >= 100000 {
		t.Fatal("snapshot bounds", size)
	}
	const capped = `{"schema_version":1,"generated_at":"2026-01-02T03:04:05.123Z","truncated":true,"original_bytes":99999,"message":"diagnostics exceeded 32768 byte cap"}`
	if result.Get("diagnostics_json_bytes").Num != float64(len(capped)) {
		t.Fatal("unexpected capped bytes")
	}
}

func TestSupportReadFailure(t *testing.T) {
	g := supportFixture(t)
	historyRun(t, g.b, "CREATE TEMP VIEW improvement_requests AS SELECT 1 AS hidden", "CREATE TEMP VIEW devices AS SELECT 1 AS hidden")
	for _, path := range []string{supportPath, supportPreviewPath} {
		jwrWant(t, supportGET(t, g, path, g.admin, 500), `{"error":"Unexpected error"}`)
	}
}
