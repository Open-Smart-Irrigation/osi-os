package main

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"

	"osi-edge/internal/jsvalue"
)

const supportTestID = "13572468-1357-4357-8357-135724681357"
const supportForm = `{"type":" BUG ","severity":"Idea","area":"SYNC","title":"Issue","description":"Example request","consent_public":true}`

func supportFileFixture(t *testing.T) grantFixture {
	t.Helper()
	g := supportFixture(t)
	rt := g.b.supportReads
	rt.requestID = func() string { return supportTestID }
	rt.entropy = func() (data [32]byte) {
		for i := range data {
			data[i] = byte(i)
		}
		return
	}
	rt.env = jwoTestParse(t, `{"DEVICE_EUI":"0016C001F1000001"}`)
	return g
}

func supportPost(t *testing.T, g grantFixture, token, body string, status int) jsvalue.Value {
	t.Helper()
	before := historyPreferenceChangeCount(t, g.b)
	w := historyPreferenceRequest(g.b, "POST", supportPath, token, "application/json", body)
	if w.Code != status {
		t.Fatalf("POST status %d, want %d", w.Code, status)
	}
	if status == 201 && w.Header().Get("Access-Control-Allow-Methods") != "GET,POST,OPTIONS" {
		t.Fatal("missing CORS")
	}
	if status < 500 && status != 201 && historyPreferenceChangeCount(t, g.b) != before {
		t.Fatal("refused request wrote rows")
	}
	result := jwoTestParse(t, w.Body.String())
	if status != 201 && result.Get("status_secret").Kind != jsvalue.Undefined {
		t.Fatal("secret on refusal")
	}
	return result
}

func supportExtra(fields string) string {
	return strings.TrimSuffix(supportForm, "}") + "," + fields + "}"
}

func TestSupportFileOptIn(t *testing.T) {
	g := supportFileFixture(t)
	rt := g.b.supportReads
	for _, omit := range []string{"now", "requestID", "entropy"} {
		copy := *rt
		switch omit {
		case "now":
			copy.now = nil
		case "requestID":
			copy.requestID = nil
		case "entropy":
			copy.entropy = nil
		}
		g.b.supportReads = &copy
		if w := historyPreferenceRequest(g.b, "POST", supportPath, g.admin, "application/json", supportForm); w.Code != 404 {
			t.Fatal(omit, w.Code)
		}
	}
	g.b.supportReads = rt
	if w := historyPreferenceRequest(g.b, "POST", supportPreviewPath, g.admin, "application/json", supportForm); w.Code != 404 {
		t.Fatal(w.Code)
	}
	if jwrDB(t, g.b, "SELECT count(*) FROM improvement_requests") != "0" {
		t.Fatal("unexpected filing")
	}
}

func TestSupportFileSession(t *testing.T) {
	g := supportFileFixture(t)
	g.b.supportReads.requestID = func() string { t.Fatal("generated ID before authorization"); return "" }
	wrong := historySessionToken(t, 2, "wrong")
	for _, mode := range []string{"0", "1"} {
		t.Setenv("OSI_SCOPED_ACCESS", mode)
		supportPost(t, g, "", supportForm, 401)
		supportPost(t, g, "Bearer bad", supportForm, 401)
		jwrWant(t, supportPost(t, g, wrong, supportForm, 401), `{"error":"User not found"}`)
	}
	historyRun(t, g.b, "UPDATE users SET disabled_at='2026-01-01' WHERE id=2", "CREATE TEMP VIEW devices AS SELECT 1 AS hidden")
	for _, mode := range []string{"0", "1"} {
		t.Setenv("OSI_SCOPED_ACCESS", mode)
		supportPost(t, g, g.collab, supportForm, 401)
	}
}

func TestSupportFileViewer(t *testing.T) {
	g := supportFileFixture(t)
	g.b.historyExec(t, "UPDATE users SET role='viewer' WHERE id=2")
	result := supportPost(t, g, g.collab, supportExtra(`"user_id":1,"request_uuid":"ignored"`), 201)
	jwrWant(t, result, `"`+supportTestID+`"`, "request_id")
	if jwrDB(t, g.b, "SELECT user_id FROM improvement_requests") != "2" {
		t.Fatal("wrong caller")
	}
	supportGET(t, g, supportPath, g.collab, 403)
	supportGET(t, g, supportPreviewPath, g.collab, 403)
	jwrWant(t, supportGET(t, g, supportPath, g.admin, 200), "[]")
	t.Setenv("OSI_SCOPED_ACCESS", "0")
	rows := supportGET(t, g, supportPath, g.collab, 200)
	if len(rows.List) != 1 {
		t.Fatal("missing caller row")
	}
	jwrWant(t, rows.List[0], `"Example request"`, "description_preview")
	g.b.supportReads.requestID = func() string { return "24681357-2468-4468-8468-246813572468" }
	supportPost(t, g, g.collab, supportForm, 201)
	if jwrDB(t, g.b, "SELECT count(*) FROM improvement_requests WHERE user_id=2") != "2" {
		t.Fatal("legacy filing")
	}
}

func TestSupportFileValidation(t *testing.T) {
	g := supportFileFixture(t)
	for _, tc := range []struct{ from, to, want string }{
		{"Issue", " a ", "Title must be 3-80 characters"},
		{"Issue", strings.Repeat("🌱", 41), "Title must be 3-80 characters"},
		{"Example request", "123456789", "Description must be 10-4000 characters"},
		{"Example request", strings.Repeat("🌱", 2001), "Description must be 10-4000 characters"},
		{"true", "1", "consent_public must be true"},
		{"true", `"true"`, "consent_public must be true"},
		{"true", "false", "consent_public must be true"},
	} {
		result := supportPost(t, g, g.admin, strings.Replace(supportForm, tc.from, tc.to, 1), 400)
		jwrWant(t, result, `"`+tc.want+`"`, "error")
	}
	for _, tc := range []struct{ from, key, allowed string }{
		{" BUG ", "type", `["bug","improvement","feedback"]`},
		{"Idea", "severity", `["cant_work","workaround","annoying","idea"]`},
		{"SYNC", "area", `["dashboard","history","analysis","copy","watering","sync","devices","system","other"]`},
	} {
		result := supportPost(t, g, g.admin, strings.Replace(supportForm, tc.from, "other-value", 1), 400)
		jwrWant(t, result, `"Invalid `+tc.key+`"`, "error")
		jwrWant(t, result, tc.allowed, "detail", "allowed")
	}
	for _, email := range []string{"bad", "two@@example.invalid", "a b@example.invalid", strings.Repeat("x", 251) + "@a.b"} {
		jwrWant(t, supportPost(t, g, g.admin, supportExtra(`"contact_email":"`+email+`"`), 400), `"Invalid contact_email"`, "error")
	}
	body := strings.Replace(supportForm, "Issue", strings.Repeat("🌱", 40), 1)
	body = strings.Replace(body, "Example request", strings.Repeat("🌱", 2000), 1)
	supportPost(t, g, g.admin, body, 201)
}

func TestSupportFileSize(t *testing.T) {
	g := supportFileFixture(t)
	body := supportExtra(`"pad":"é"`)
	at := func(size int) string { return strings.Replace(body, "é", "é"+strings.Repeat("x", size-len(body)), 1) }
	jwrWant(t, supportPost(t, g, g.admin, at(65536), 413), `{"error":"Request body must be less than 65536 bytes"}`)
	// Wire whitespace is absent from JSON.stringify's byte count.
	supportPost(t, g, g.admin, "  "+at(65535), 201)
}

func TestSupportFileEvent(t *testing.T) {
	g := supportFileFixture(t)
	g.b.historyExec(t, "CREATE TEMP VIEW devices AS SELECT 1 AS hidden")
	body := supportExtra(`"contact_email":" person@example.invalid ","expected":"  ","actual":"a\r\nb","steps":"token=example","consent_diagnostics":"false"`)
	result := supportPost(t, g, g.admin, body, 201)
	secret := fmt.Sprintf("%x", g.b.supportReads.entropy())
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(secret)))
	if len(result.Fields) != 3 || result.Get("status_secret").MustString() != secret {
		t.Fatal("unexpected creation response")
	}
	jwrWant(t, result, `"QUEUED"`, "local_status")
	if jwrDB(t, g.b, `SELECT count(*) FROM improvement_requests WHERE request_uuid=? AND status_secret_hash=? AND
 local_status='QUEUED' AND sync_version=1 AND consent_public=1 AND consent_diagnostics=0 AND diagnostics_json='{}'
 AND submitted_at=? AND created_at=submitted_at AND updated_at=submitted_at`, supportTestID, digest, supportAt) != "1" {
		t.Fatal("request mismatch")
	}
	if jwrDB(t, g.b, `SELECT count(*) FROM sync_outbox WHERE aggregate_type='WORK_REQUEST'`) != "1" {
		t.Fatal("expected one event")
	}
	event := jwrDB(t, g.b, `SELECT payload_json FROM sync_outbox WHERE event_uuid=? AND aggregate_key=? AND op='WORK_REQUEST_SUBMITTED'
 AND sync_version=1 AND delivered_at IS NULL AND occurred_at=? AND gateway_device_eui='0016C001F1000001'`, "work-request-"+supportTestID, supportTestID, supportAt)
	want := `{"contract_version":1,"schema_version":1,"request_id":"` + supportTestID + `","type":"bug","title":"Issue","contact_email":"person@example.invalid","description":"Example request","expected":null,"actual":"a\nb","steps":"[REDACTED]","area":"sync","severity":"idea","consent_public":true,"consent_diagnostics":false,"diagnostics":{},"gateway_device_eui":"0016C001F1000001","status_secret_hash":"` + digest + `","gui_user":{"local_user_id":1},"sync_version":1,"occurred_at":"` + supportAt + `"}`
	if event != want || strings.Contains(event, secret) {
		t.Fatal("unexpected event bytes")
	}
	list := jwrJSON(t, supportGET(t, g, supportPath, g.admin, 200))
	for _, private := range []string{secret, digest, "status_secret", "person@example.invalid"} {
		if strings.Contains(list, private) {
			t.Fatal("private field in list")
		}
	}
}

func TestSupportFileDiagnostics(t *testing.T) {
	g := supportFileFixture(t)
	historyRun(t, g.b, membershipRows)
	g.b.supportReads.flow = jwoTestParse(t, `{"sync_state":{"lastError":{"message":"password=example"}}}`)
	body := supportExtra(`"current_route":"fallback","diagnostics_json":"untrusted","steps":"` + strings.Repeat("x", 2002) + `"`)
	result := g.request(t, "POST", supportPath+"?route=preferred", g.admin, body, 201)
	data := jwrDB(t, g.b, "SELECT diagnostics_json FROM improvement_requests WHERE consent_diagnostics=1 AND length(steps)=2000 AND contact_email IS NULL")
	if strings.Contains(data, result.Get("status_secret").MustString()) || strings.Contains(data, "untrusted") {
		t.Fatal("unexpected diagnostics input")
	}
	stored := jwoTestParse(t, data)
	jwrWant(t, stored, `"0016C001F1000001"`, "gateway_identity", "gateway_device_eui")
	jwrWant(t, stored, `"preferred"`, "gui", "current_route")
	jwrWant(t, stored, `"[REDACTED]"`, "sync", "last_error", "message")
	preview := supportGET(t, g, supportPreviewPath+"?route=preferred", g.admin, 200)
	if preview.Get("diagnostics_json_bytes").Num != float64(len(data)) {
		t.Fatal("preview size mismatch")
	}
	jwrWant(t, preview, `"[REDACTED]"`, "diagnostics", "gateway_identity", "gateway_device_eui")
	if jwrDB(t, g.b, `SELECT json_extract(payload_json,'$.diagnostics') FROM sync_outbox WHERE op='WORK_REQUEST_SUBMITTED'`) != data {
		t.Fatal("outbox diagnostics mismatch")
	}
}

func TestSupportFileCap(t *testing.T) {
	g := supportFileFixture(t)
	items := jsvalue.Arr()
	for i := 0; i < 20; i++ {
		items.List = append(items.List, jsvalue.Str(strings.Repeat("界", 240)))
	}
	p := jsvalue.Property
	g.b.supportReads.flow = jsvalue.Obj(p("guiVersion", jsvalue.Arr(items, items, items)))
	preview := supportGET(t, g, supportPreviewPath, g.admin, 200)
	supportPost(t, g, g.admin, supportExtra(`"consent_diagnostics":"unknown"`), 201)
	raw := jwrDB(t, g.b, "SELECT diagnostics_json FROM improvement_requests")
	notice := jwoTestParse(t, raw)
	jwrWant(t, notice, "true", "truncated")
	if notice.Get("original_bytes").Num < 32768 || float64(len(raw)) != preview.Get("diagnostics_json_bytes").Num {
		t.Fatal("cap mismatch")
	}
}

func TestSupportFileRollback(t *testing.T) {
	g := supportFileFixture(t)
	g.b.historyExec(t, `CREATE TEMP TRIGGER reject_support BEFORE INSERT ON sync_outbox WHEN NEW.op='WORK_REQUEST_SUBMITTED'
 BEGIN SELECT RAISE(ABORT,'synthetic failure'); END`)
	jwrWant(t, supportPost(t, g, g.admin, supportForm, 500), `{"error":"Unexpected error"}`)
	if jwrDB(t, g.b, "SELECT count(*) FROM improvement_requests") != "0" || jwrDB(t, g.b, "SELECT count(*) FROM sync_outbox WHERE op='WORK_REQUEST_SUBMITTED'") != "0" {
		t.Fatal("partial insert")
	}
	g.b.historyExec(t, "DROP TRIGGER reject_support")
	supportPost(t, g, g.admin, supportForm, 201)
	first := jwrDB(t, g.b, "SELECT payload_json FROM sync_outbox WHERE op='WORK_REQUEST_SUBMITTED'")
	jwrWant(t, supportPost(t, g, g.admin, strings.Replace(supportForm, "Issue", "Changed", 1), 500), `{"error":"Unexpected error"}`)
	if jwrDB(t, g.b, "SELECT count(*) FROM improvement_requests WHERE title='Issue'") != "1" || jwrDB(t, g.b, "SELECT payload_json FROM sync_outbox WHERE op='WORK_REQUEST_SUBMITTED'") != first {
		t.Fatal("duplicate changed original")
	}
}

func TestSupportFileConsent(t *testing.T) {
	g := supportFileFixture(t)
	g.b.historyExec(t, "CREATE TEMP VIEW devices AS SELECT 1 AS hidden")
	// A missing devices table must fail consented collection but never defeat an opt-out.
	jwrWant(t, supportPost(t, g, g.admin, supportForm, 500), `{"error":"Unexpected error"}`)
	for i, literal := range []string{"false", "0", `"0"`, `"false"`} {
		g.b.supportReads.requestID = func() string { return fmt.Sprintf("13572468-1357-4357-8357-%012d", i) }
		supportPost(t, g, g.admin, supportExtra(`"consent_diagnostics":`+literal), 201)
	}
	if jwrDB(t, g.b, "SELECT count(*) FROM improvement_requests WHERE consent_diagnostics=0 AND diagnostics_json='{}'") != "4" || jwrDB(t, g.b, "SELECT count(*) FROM sync_outbox WHERE op='WORK_REQUEST_SUBMITTED'") != "4" {
		t.Fatal("consent handling changed")
	}
}
