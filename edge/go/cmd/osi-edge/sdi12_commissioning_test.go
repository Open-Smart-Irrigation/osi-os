package main

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"modernc.org/sqlite"

	"osi-edge/internal/jsvalue"
)

func TestSDI12RecipeCompile(t *testing.T) {
	canonical, ok := sdi12Canonicalize(jsvalue.Str(sdi12TestLayout()))
	if !ok {
		t.Fatal("test layout refused")
	}
	if got := sdi12JSON(canonical.depths); got !=
		`{"vwc_1":10,"soil_vic_1":10,"vwc_2":20,"vwc_3":30,"vwc_4":40,"vwc_5":50,"soil_vic_5":50,"vwc_6":60,"vwc_7":80,"vwc_8":100}` {
		t.Errorf("depths = %s", got)
	}
	// Eight moisture values take M!, D1! and D2!; two TriSCAN values M2!.
	var slots []string
	for _, slot := range canonical.recipe.Get("slots").List {
		slots = append(slots, slot.Get("command").MustString()+" "+slot.Get("cut").MustString())
	}
	if got := strings.Join(slots, "|"); got != "0M!,1,1,2 30,2,2~28|0D1!,0,0,2 30,2,2~28|0D2!,0,0,2 21,2,2~19|0M2!,1,1,2 21,2,2~19" {
		t.Errorf("slots = %s", got)
	}
	var frames []string
	for _, frame := range canonical.recipe.Get("frames").List {
		frames = append(frames, frame.Get("purpose").MustString()+"="+frame.Get("hex").MustString())
	}
	want := []string{"power_window=07031F40", "all_data_mode=AB01", "payload_version=AE02", "data_uplink=AD01",
		"newline_disabled=A500", "sdi12_timing=A90D09",
		"command_1=AF010106304D2101010200", "cut_1=AF0102041E02021C00",
		"command_2=AF0201073044312100000200", "cut_2=AF0202041E02021C00",
		"command_3=AF0301073044322100000200", "cut_3=AF0302041502021300",
		"command_4=AF040107304D322101010200", "cut_4=AF0402041502021300",
		"clear_unused_tail=09050F", "normal_interval=010004B0"}
	if got, wantText := strings.Join(frames, " "), strings.Join(want, " "); got != wantText {
		t.Errorf("frames:\n got %s\nwant %s", got, wantText)
	}
	if hash := canonical.recipe.Get("layoutHash").MustString(); hash != sdi12SHA256(canonical.layout) || hash != canonical.hash {
		t.Errorf("layoutHash = %s", hash)
	}
}

func TestSDI12IdentifyFrameAndMatch(t *testing.T) {
	for command, want := range map[string]string{"?!": "a8023f21010100", "3I!": "a8033349" + "21010100"} {
		frame, ok := sdi12IdentifyFrame(command)
		if !ok || hex.EncodeToString(frame) != want {
			t.Errorf("%s: %x %v", command, frame, ok)
		}
	}
	if _, ok := sdi12IdentifyFrame("33I!"); ok {
		t.Error("two-character address accepted")
	}
	for reply, want := range map[string]string{
		"013SENTEK  XEPI  100":      "SENTEK_ENVIROSCAN",
		"013sentek  ipi   100":      "SENTEK_ENVIROSCAN",
		"013SENTEK  XEPI":           "",
		"013ACME    XEPI  100":      "",
		"013\u017fENTEK  XEPI  100": "", // no Unicode case folding
	} {
		if got := sdi12MatchProfile(jsvalue.Str(reply)); got != want {
			t.Errorf("%q matched %q, want %q", reply, got, want)
		}
	}
}

func TestSDI12DeadlineBoundaries(t *testing.T) {
	deadline := "2026-10-28T22:00:00.000Z"
	row := jsvalue.Obj(jsvalue.Property("commissioning_deadline_at", jsvalue.Str(deadline)))
	at := time.Date(2026, 10, 28, 22, 0, 0, 0, time.UTC)
	if !sdi12DeadlineReached(row, at) || sdi12DeadlineReached(row, at.Add(-time.Millisecond)) {
		t.Error("deadline is reached exactly at its millisecond")
	}
	if sdi12DeadlineReached(jsvalue.Obj(jsvalue.Property("commissioning_deadline_at", jsvalue.Nil())), at) {
		t.Error("a missing deadline expired")
	}
	if sdi12StrictlyAfter(at, jsvalue.Str(deadline)) || !sdi12StrictlyAfter(at.Add(time.Millisecond), jsvalue.Str(deadline)) {
		t.Error("an observation must come strictly after the boundary")
	}
	if got := sdi12ISO(at.Add(-sdi12CommissioningWindow)); got != "2026-10-28T10:00:00.000Z" {
		t.Errorf("window start = %s", got)
	}
}

// Two matching readings after the queue drained make the recipe compatible.
func TestSDI12IngestRecipeObservation(t *testing.T) {
	r := sdi12NewRig(t)
	canonical, _ := sdi12Canonicalize(jsvalue.Str(sdi12TestLayout()))
	recipe := sdi12JSON(canonical.recipe)
	r.exec(`INSERT INTO sdi12_recipe_deployments(deveui,desired_version,desired_layout_hash,desired_recipe_json,status,queue_drained_at,updated_at)
		VALUES (?,1,?,?,'queued','2026-10-28T09:00:00.000Z','2026-10-28T09:00:00.000Z')`, sdi12TestEUI, canonical.hash, recipe)
	early := sdi12TestFrame(1, sdi12TestRaw)
	early["time"] = "2026-10-28T09:00:00.000Z" // not after the drain
	first := sdi12TestFrame(2, sdi12TestRaw)
	first["time"] = "2026-10-28T10:00:00.000Z"
	second := sdi12TestFrame(3, sdi12TestRaw)
	second["time"] = "2026-10-28T10:01:00.000Z"
	r.mustSend(early)
	r.expect("SELECT status||' '||observed_count FROM sdi12_recipe_deployments", "queued 0")
	r.mustSend(first)
	r.expect("SELECT status||' '||observed_count FROM sdi12_recipe_deployments", "observed_once 1")
	r.mustSend(second)
	r.expect("SELECT status||' '||observed_count||' '||compatible_at FROM sdi12_recipe_deployments",
		"observed_compatible 2 2026-10-28T10:01:00.000Z")
	if got := r.text("SELECT compatible_layout_json FROM sdi12_recipe_deployments"); got != sdi12JSON(canonical.layout) {
		t.Errorf("compatible layout = %s", got)
	}
	if got := r.text("SELECT compatible_recipe_json FROM sdi12_recipe_deployments"); got != recipe {
		t.Error("compatible recipe differs from the desired recipe")
	}
	r.counts(3, 3, 0)
}

// An unconfigured Sentek probe starts discovery on its first stored reading;
// the single-address reply moves the attempt to identifying.
func TestSDI12IngestFirstJoinDiscovery(t *testing.T) {
	r := sdi12NewRig(t)
	r.exec("UPDATE devices SET sdi12_probe_status=NULL, sdi12_channel_layout_json=NULL, chirpstack_app_id='app-1'")
	r.mustSend(sdi12TestFrame(1, sdi12TestRaw))
	r.expect("SELECT sdi12_probe_status FROM devices", "pending_identify")
	r.expect("SELECT stage||' '||COALESCE(discovered_address,'null') FROM sdi12_identify_attempts", "discovering null")
	reply := sdi12TestEnvelope(2, 100, map[string]any{"datas_sum": "0\r\n"}, []byte("0"))
	r.mustSend(reply)
	r.expect("SELECT stage||' '||discovered_address FROM sdi12_identify_attempts", "identifying 0")
	r.expect("SELECT sdi12_probe_status FROM devices", "pending_identify")
	// A replay after a restart is refused by its durable receipt.
	r.exec("UPDATE sdi12_identify_attempts SET stage='discovering', discovered_address=NULL")
	r.restart()
	r.mustSend(reply)
	r.expect("SELECT stage FROM sdi12_identify_attempts", "discovering")
	// A configured probe never starts Identify on its own.
	r.exec("DELETE FROM sdi12_identify_attempts")
	r.exec("UPDATE devices SET sdi12_probe_status='manual', sdi12_channel_layout_json=?", sdi12TestLayout())
	r.mustSend(sdi12TestFrame(3, sdi12TestRaw))
	r.expect("SELECT COUNT(*) FROM sdi12_identify_attempts", "0")
}

func sdi12RetentionRig(t *testing.T) (*sdi12Rig, *sql.Conn) {
	r := sdi12NewRig(t)
	pool, err := sql.Open(nodeTextDriver, "file:"+r.path)
	if err != nil {
		t.Fatal(err)
	}
	pool.SetMaxOpenConns(1)
	t.Cleanup(func() { pool.Close() })
	conn, err := pool.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return r, conn
}

func (r *sdi12Rig) archiveRow(receivedAt string) {
	r.t.Helper()
	r.exec(`INSERT INTO sdi12_transmissions(deveui,received_at,raw_ascii,frames_json,context_json) VALUES (?,?,'x','[]','{}')`,
		sdi12TestEUI, receivedAt)
}

func TestSDI12RetentionFreeSpace(t *testing.T) {
	r, _ := sdi12RetentionRig(t)
	r.archiveRow(sdi12ISO(time.Now().Add(-24 * time.Hour)))
	saved := sdi12RetentionFreeBytes
	t.Cleanup(func() { sdi12RetentionFreeBytes = saved })
	for _, tc := range []struct {
		free   int64
		err    error
		reason string
	}{
		{sdi12EmergencyFreeBytes - 1, nil, "disk_critical"},
		{sdi12EmergencyFreeBytes, nil, "pressure_protected"}, // the only row is a day old
		{sdi12MinFreeBytes - 1, nil, "pressure_protected"},
		{sdi12MinFreeBytes, nil, "idle"},
		{0, errors.New("statfs failed"), "disk_probe_failed"},
	} {
		sdi12RetentionFreeBytes = func(string) (int64, error) { return tc.free, tc.err }
		result, err := r.b.sdi12Maintain(t.Context())
		if err != nil || result.reason != tc.reason || result.deleted != 0 {
			t.Errorf("free %d: %+v %v, want %s", tc.free, result, err, tc.reason)
		}
	}
	r.expect("SELECT COUNT(*) FROM sdi12_transmissions", "1")
}

func TestSDI12RetentionCutoff(t *testing.T) {
	r, conn := sdi12RetentionRig(t)
	now := time.Date(2027, 10, 28, 10, 0, 0, 0, time.UTC)
	for range 9 {
		r.archiveRow("2026-01-01T00:00:00.000Z")
	}
	r.archiveRow("2026-10-28T10:00:00.000Z") // exactly 365 days old
	r.archiveRow("2026-10-28T10:00:00.001Z")
	plenty := func() (int64, error) { return 2 * sdi12MinFreeBytes, nil }
	for _, want := range []struct {
		reason  string
		deleted int64
	}{{"expired", 8}, {"expired", 2}, {"idle", 0}} {
		result, err := sdi12Prune(t.Context(), conn, now, plenty, 2*sdi12MinFreeBytes)
		if err != nil || result.reason != want.reason || result.deleted != want.deleted {
			t.Fatalf("%+v %v, want %+v", result, err, want)
		}
	}
	r.expect("SELECT received_at FROM sdi12_transmissions", "2026-10-28T10:00:00.001Z")
}

func TestSDI12RetentionPressure(t *testing.T) {
	r, conn := sdi12RetentionRig(t)
	now := time.Date(2027, 1, 31, 0, 0, 0, 0, time.UTC)
	for range 3 {
		r.archiveRow("2026-12-31T23:59:59.999Z") // older than 30 days
	}
	r.archiveRow("2027-01-02T00:00:00.000Z")
	low := int64(512 << 20)
	grown := func() (int64, error) { return low + 1, nil }
	result, err := sdi12Prune(t.Context(), conn, now, grown, low)
	if err != nil || result.reason != "pressure" || result.deleted != 3 || result.reusable == nil {
		t.Fatalf("%+v %v", result, err)
	}
	state := r.text("SELECT value FROM app_settings WHERE key=?", sdi12PressureKey)
	if !strings.HasPrefix(state, `{"deleted":3,"batchId":"`) || !strings.HasSuffix(state, `","confirmed":true}`) {
		t.Errorf("pressure state = %s", state)
	}
	result, err = sdi12Prune(t.Context(), conn, now, grown, low)
	if err != nil || result.reason != "pressure_protected" || result.deleted != 0 {
		t.Fatalf("%+v %v", result, err)
	}
	// A batch that frees nothing stalls the episode until space recovers.
	r.archiveRow("2026-12-01T00:00:00.000Z")
	r.archiveRow("2026-12-01T00:00:00.000Z")
	same := func() (int64, error) { return low, nil }
	if result, err = sdi12Prune(t.Context(), conn, now, same, low); err != nil || result.reason != "pressure_stalled" || result.deleted != 2 {
		t.Fatalf("%+v %v", result, err)
	}
	r.archiveRow("2026-12-01T00:00:00.000Z")
	if result, err = sdi12Prune(t.Context(), conn, now, same, low); err != nil || result.reason != "pressure_stalled" || result.deleted != 0 {
		t.Fatalf("%+v %v", result, err)
	}
	if result, err = sdi12Prune(t.Context(), conn, now, same, sdi12PressureRecoveryBytes); err != nil || result.reason != "idle" {
		t.Fatalf("%+v %v", result, err)
	}
	r.expect("SELECT COUNT(*) FROM app_settings WHERE key='"+sdi12PressureKey+"'", "0")
}

// Retention runs on the guarded shared connection with busy_timeout=0 and
// wal_autocheckpoint=0 for the tick only: another writer is met at once, and
// after a busy, failed or canceled tick the connection is back at the shared
// 5000/1000 with no transaction open, or it is discarded.
func TestSDI12RetentionSharedConnection(t *testing.T) {
	r, other := sdi12RetentionRig(t)
	saved := sdi12RetentionFreeBytes
	t.Cleanup(func() { sdi12RetentionFreeBytes = saved })
	shared := func() {
		t.Helper()
		r.expect("PRAGMA busy_timeout", "5000")
		r.expect("PRAGMA wal_autocheckpoint", "1000")
	}
	writable := func() { // fails at once if the farm connection kept a transaction
		t.Helper()
		if _, err := other.ExecContext(t.Context(), "BEGIN IMMEDIATE"); err != nil {
			t.Fatalf("farm connection left a write lock: %v", err)
		}
		if _, err := other.ExecContext(t.Context(), "ROLLBACK"); err != nil {
			t.Fatal(err)
		}
	}
	shared()
	r.exec("CREATE TEMP TABLE marker(x)") // exists only on this connection
	old := sdi12ISO(time.Now().Add(-60 * 24 * time.Hour))
	for range 3 {
		r.archiveRow(old)
	}
	low := int64(512 << 20)
	sdi12RetentionFreeBytes = func(string) (int64, error) { return sdi12MinFreeBytes, nil }
	if result, err := r.b.sdi12Maintain(t.Context()); err != nil || result.reason != "idle" {
		t.Fatalf("idle tick: %+v %v", result, err)
	}
	shared()
	r.expect("SELECT COUNT(*) FROM temp.marker", "0")

	sdi12RetentionFreeBytes = func(string) (int64, error) { return low, nil }
	if _, err := other.ExecContext(t.Context(), "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	result, err := r.b.sdi12Maintain(t.Context())
	if elapsed := time.Since(start); err != nil || result.reason != "busy" || elapsed > time.Second {
		t.Fatalf("busy tick: %+v %v after %v", result, err, elapsed)
	}
	if _, err := other.ExecContext(t.Context(), "ROLLBACK"); err != nil {
		t.Fatal(err)
	}
	shared()
	r.expect("SELECT COUNT(*) FROM temp.marker", "0")

	// A failing write inside the pressure transaction rolls the batch back.
	r.exec(`CREATE TEMP TRIGGER refuse_episode BEFORE INSERT ON main.app_settings
		BEGIN SELECT RAISE(ABORT, 'synthetic refusal'); END`)
	result, err = r.b.sdi12Maintain(t.Context())
	if err == nil || !strings.Contains(err.Error(), "synthetic refusal") || strings.Contains(err.Error(), "discarded") {
		t.Fatalf("refused tick: %+v %v", result, err)
	}
	r.exec("DROP TRIGGER temp.refuse_episode")
	shared()
	writable()
	r.expect("SELECT COUNT(*) FROM sdi12_transmissions", "3")
	r.expect("SELECT COUNT(*) FROM app_settings WHERE key='"+sdi12PressureKey+"'", "0")

	// A cancellation interrupts a statement held in a slow TEMP trigger. The
	// timer starts at the free-space probe just before that statement.
	r.exec("CREATE TEMP TABLE filler(x)")
	r.exec("WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM n WHERE x < 2000) INSERT INTO temp.filler SELECT x FROM n")
	slow := "BEGIN SELECT COUNT(*) FROM temp.filler a, temp.filler b, temp.filler c; END"
	interruptedBy := func(probe int, free int64) (sdi12Maintenance, error) {
		t.Helper()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		probes := 0
		sdi12RetentionFreeBytes = func(string) (int64, error) {
			if probes++; probes == probe {
				time.AfterFunc(200*time.Millisecond, cancel)
				return free, nil
			}
			return low, nil
		}
		result, err := r.b.sdi12Maintain(ctx)
		var interrupted *sqlite.Error
		if !errors.As(err, &interrupted) || interrupted.Code()&0xff != 9 { // SQLITE_INTERRUPT
			t.Fatalf("probe %d: %+v %v, want an interrupted statement", probe, result, err)
		}
		return result, err
	}

	// Canceled after the batch committed, while confirming it: the settings
	// are restored with a context the cancellation cannot reach, and the
	// connection is kept.
	r.exec("CREATE TEMP TRIGGER slow_confirm AFTER UPDATE ON main.app_settings " + slow)
	if _, err := interruptedBy(2, low+1); strings.Contains(err.Error(), "discarded") {
		t.Fatalf("canceled confirmation discarded the connection: %v", err)
	}
	r.exec("DROP TRIGGER temp.slow_confirm")
	shared()
	writable()
	r.expect("SELECT COUNT(*) FROM temp.marker", "0")
	r.expect("SELECT COUNT(*) FROM sdi12_transmissions", "0")
	if state := r.text("SELECT value FROM app_settings WHERE key=?", sdi12PressureKey); !strings.HasSuffix(state, `"confirmed":false}`) {
		t.Errorf("pressure state = %s", state)
	}

	// Canceled inside the batch: SQLite rolls the interrupted transaction
	// back itself, the explicit ROLLBACK then fails, and the connection is
	// discarded; the next one comes from the shared DSN.
	r.exec("DELETE FROM app_settings WHERE key=?", sdi12PressureKey)
	for range 3 {
		r.archiveRow(old)
	}
	r.exec("CREATE TEMP TRIGGER slow_delete AFTER DELETE ON main.sdi12_transmissions " + slow)
	if _, err := interruptedBy(1, low); !strings.Contains(err.Error(), "SDI12 retention discarded the farm connection") {
		t.Fatalf("interrupted batch kept the connection: %v", err)
	}
	shared()
	writable()
	r.expect("SELECT COUNT(*) FROM sdi12_transmissions", "3")
	r.expect("SELECT COUNT(*) FROM app_settings WHERE key='"+sdi12PressureKey+"'", "0")
	if _, err := r.b.db.ExecContext(t.Context(), "SELECT COUNT(*) FROM temp.marker"); err == nil {
		t.Error("the TEMP table survived a discarded connection")
	}

	// restore(true) discards the connection even when the values are back.
	r.exec("CREATE TEMP TABLE marker(x)")
	conn, err := r.b.db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	restore, err := sdi12MaintenancePragmas(t.Context(), conn.Conn)
	if err != nil {
		t.Fatal(err)
	}
	if err := restore(true); err == nil || err.Error() != "SDI12 retention discarded the farm connection" {
		t.Errorf("restore(true) = %v", err)
	}
	conn.Close()
	shared()
	if _, err := r.b.db.ExecContext(t.Context(), "SELECT COUNT(*) FROM temp.marker"); err == nil {
		t.Error("the TEMP table survived restore(true)")
	}
}

// Build Telemetry's getProfileKind: SDI-12 is published with its own
// deviceType and wins over DRAGINO; LSN50 wins over STREGA.
func TestSDI12TelemetryType(t *testing.T) {
	for key, value := range map[string]string{"CHIRPSTACK_PROFILE_KIWI": "p-kiwi", "CHIRPSTACK_PROFILE_CLOVER": "",
		"CHIRPSTACK_PROFILE_SDI12": "p-sdi12", "CHIRPSTACK_PROFILE_LSN50": "p-lsn50",
		"CHIRPSTACK_PROFILE_STREGA": "p-strega", "CHIRPSTACK_PROFILE_STREGA_GEN2": ""} {
		t.Setenv(key, value)
	}
	for _, tc := range []struct{ id, name, want string }{
		{"p-kiwi", "", "KIWI_SENSOR"},
		{" p-sdi12 ", "", "DRAGINO_SDI12"},
		{"other", "Dragino SDI-12", "DRAGINO_SDI12"}, // SDI-12 wins over DRAGINO
		{"other", "sdi12 probe", "DRAGINO_SDI12"},
		{"p-lsn50", "", "DRAGINO_LSN50"},
		{"other", "Dragino LSN50", "DRAGINO_LSN50"},
		{"other", "Dragino node", "DRAGINO_LSN50"},
		{"p-strega", "LSN50", "DRAGINO_LSN50"},
		{"p-strega", "", "STREGA_VALVE"},
		{"other", "Strega Gen2", "STREGA_VALVE"},
		{"", "", "KIWI_SENSOR"},
	} {
		if got := kiwiTelemetryType(jsvalue.Str(tc.id), jsvalue.Str(tc.name)); got != tc.want {
			t.Errorf("%q/%q = %q, want %q", tc.id, tc.name, got, tc.want)
		}
	}
}

func (r *sdi12Rig) call(method, path, bearer, body string) (int, string) {
	r.t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", bearer)
	w := httptest.NewRecorder()
	r.b.ServeHTTP(w, req)
	return w.Code, w.Body.String()
}

// Legacy mode: config, Identify and the deployment routes work on an
// unlinked gateway; without ChirpStack a deployment fails closed.
func TestSDI12CommissioningRoutes(t *testing.T) {
	t.Setenv("OSI_SCOPED_ACCESS", "0")
	t.Setenv("CHIRPSTACK_API_URL", "")
	r := sdi12NewRig(t)
	r.exec("UPDATE devices SET sdi12_probe_status=NULL, sdi12_channel_layout_json=NULL, chirpstack_app_id='app-1'")
	owner := sdi12ProfileTestBearer(t, 1, "owner", 0)
	base := "/api/devices/" + sdi12TestEUI + "/sdi12/"

	status, body := r.call("POST", base+"identify", owner, "")
	if status != 202 || body != `{"status":"pending_identify"}` {
		t.Fatalf("identify = %d %s", status, body)
	}
	r.expect("SELECT stage||' '||COALESCE(discovered_address,'null') FROM sdi12_identify_attempts", "discovering null")
	r.expect("SELECT sdi12_probe_status FROM devices", "pending_identify")

	layout := `{"probe_profile":"SENTEK_ENVIROSCAN","address":"0","sensors":` +
		strings.TrimSuffix(strings.SplitN(sdi12TestLayout(), `"sensors":`, 2)[1], "}") + "}"
	status, body = r.call("PUT", base+"config", owner, layout)
	if status != 200 || !strings.Contains(body, `"layout_status":"configured","deployment_status":"not_applied"`) {
		t.Fatalf("config = %d %s", status, body)
	}
	r.expect("SELECT sdi12_probe_status FROM devices", "manual")
	status, body = r.call("POST", base+"identify", owner, "")
	if status != 202 {
		t.Fatalf("identify = %d %s", status, body)
	}
	r.expect("SELECT stage FROM sdi12_identify_attempts", "identifying")

	for _, action := range []string{"recipe/apply", "recipe/rollback"} {
		if status, body = r.call("POST", base+action, owner, `{"x":1}`); status != 400 {
			t.Errorf("%s with a body = %d %s", action, status, body)
		}
		if status, body = r.call("POST", base+action, owner, ""); status != 500 ||
			body != `{"message":"SDI-12 recipe deployment failed","code":"deployment_failed"}` {
			t.Errorf("%s without ChirpStack = %d %s", action, status, body)
		}
	}
	if status, _ = r.call("POST", "/api/devices/A840410000000002/sdi12/identify", owner, ""); status != 404 {
		t.Errorf("unknown device = %d", status)
	}
	if status, _ = r.call("PUT", base+"config", "", layout); status != 401 {
		t.Errorf("no bearer = %d", status)
	}
}
