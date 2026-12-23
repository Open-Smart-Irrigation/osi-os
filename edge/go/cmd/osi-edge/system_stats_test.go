package main

import (
	"fmt"
	"io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	statsZone  = "/sys/class/thermal/thermal_zone0/"
	statsHwmon = "/sys/class/hwmon/hwmon0/"
)

type statsRig struct {
	t    *testing.T
	b    *backend
	root string
}

// newStatsRig serves a synthetic image root: no host proc or sysfs is read.
func newStatsRig(t *testing.T, scoped string) *statsRig {
	t.Helper()
	t.Setenv("AUTH_TOKEN_SECRET", historyTestSecret)
	t.Setenv("OSI_SCOPED_ACCESS", scoped)
	rig := &statsRig{t: t, b: &backend{}, root: t.TempDir()}
	t.Setenv("OSI_EDGE_DATA_ROOT", rig.root)
	db, err := openDB(copySeed(t, t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	rig.b.db = db
	rig.exec(`INSERT INTO users(id,username,password_hash,created_at,role,user_uuid) VALUES
		(1,'farmer','synthetic-unused','2026-01-01','admin','stats-admin'),
		(2,'viewer','synthetic-unused','2026-01-01','viewer','stats-viewer')`)
	rig.b.fan.sysfs = runtimeFanRoot(false)
	rig.b.fan.write = func(path, value string) error {
		t.Errorf("GET wrote %s=%s", path, value)
		return fs.ErrPermission
	}
	for path, content := range map[string]string{
		statsZone + "temp":               "48234\n",
		statsZone + "mode":               "enabled\n",
		statsZone + "policy":             "step_wise\n",
		statsZone + "available_policies": "step_wise user_space \n",
		statsZone + "cdev0/type":         "pwm-fan\n",
		statsHwmon + "name":              "pwmfan\n",
		statsHwmon + "pwm1":              "75\n",
		"/proc/loadavg":                  "0.125 1.005 2.5 1/234 5678\n",
		"/proc/meminfo":                  "MemTotal:        4194304 kB\nMemFree:             100 kB\nMemAvailable:    1048576 kB\n",
		"/proc/stat":                     "cpu  9 9\ncpu0 1 1\ncpu1 1 1\ncpu2 1 1\ncpu3 1 1\nintr 7\n",
	} {
		rig.set(path, content)
	}
	return rig
}

func (rig *statsRig) exec(statement string) {
	rig.t.Helper()
	if _, err := rig.b.db.ExecContext(rig.t.Context(), statement); err != nil {
		rig.t.Fatal(err)
	}
}

func (rig *statsRig) set(path, content string) {
	rig.t.Helper()
	writeFixture(rig.t, filepath.Join(rig.root, path), []byte(content))
}

func (rig *statsRig) remove(path string) {
	rig.t.Helper()
	if err := os.RemoveAll(filepath.Join(rig.root, path)); err != nil {
		rig.t.Fatal(err)
	}
}

func (rig *statsRig) get(authorization string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, "/api/system/stats", nil)
	r.Header.Set("Authorization", authorization)
	w := httptest.NewRecorder()
	rig.b.ServeHTTP(w, r)
	return w
}

// body is the response to an admin session with the wanted status.
func (rig *statsRig) body(status int) string {
	rig.t.Helper()
	w := rig.get(historySessionToken(rig.t, 1, "farmer"))
	if w.Code != status {
		rig.t.Fatalf("status = %d %s, want %d", w.Code, w.Body, status)
	}
	return w.Body.String()
}

func (rig *statsRig) has(want string) {
	rig.t.Helper()
	if got := rig.body(200); !strings.Contains(got, want) {
		rig.t.Errorf("body = %s, want %s", got, want)
	}
}

const statsDatabaseJSON = `"database":{"status":"not_checked","detail":null,"check":"quick_check","check_ms":null,"timeout_ms":null,"driver_mode":null,"driver_error":null,"native_addons":null,"module_conflict":false,"module_paths":null,"attempts":0,"retry_in_ms":null,"health_state":"database_not_checked"}`

// state is everything a write by the route could change: the image tree, the
// database files and the connection's row change count.
func (rig *statsRig) state() map[string]string {
	rig.t.Helper()
	state := map[string]string{}
	err := filepath.WalkDir(rig.root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			state[path] = "directory"
			return nil
		}
		state[path] = string(readFixture(rig.t, path))
		return nil
	})
	if err != nil {
		rig.t.Fatal(err)
	}
	for _, path := range []string{rig.b.db.path, rig.b.db.path + "-wal"} {
		state[path] = string(readFixture(rig.t, path))
	}
	var changes int
	if err := rig.b.db.QueryRowContext(rig.t.Context(), "SELECT total_changes()").Scan(&changes); err != nil {
		rig.t.Fatal(err)
	}
	state["total_changes"] = fmt.Sprint(changes)
	return state
}

func TestSystemStatsFieldsAndReadOnly(t *testing.T) {
	rig := newStatsRig(t, "0")
	before := rig.state()
	w := rig.get(historySessionToken(t, 1, "farmer"))
	want := `{"cpu_temp_c":48.2,"mem_total_mb":4096,"mem_used_mb":3072,"mem_free_mb":1024,"mem_percent":75,` +
		`"load_1":0.13,"load_5":1,"load_15":2.5,"cpu_count":4,"restartPending":null,` +
		`"fan_available":true,"fan_mode":"pwm","fan_value":75,"fan_max":255,"fan_control_mode":"auto",` +
		statsDatabaseJSON + "}"
	if w.Code != 200 || w.Body.String() != want {
		t.Errorf("response = %d %s\nwant 200 %s", w.Code, w.Body, want)
	}
	if got := w.Header().Get("Access-Control-Allow-Methods"); got != "GET,POST,PUT,OPTIONS" {
		t.Errorf("Access-Control-Allow-Methods = %q", got)
	}
	if !maps.Equal(before, rig.state()) {
		t.Error("GET changed the image tree or the database")
	}
	if rig.b.fan.settled || rig.b.fan.stopped {
		t.Error("GET changed the fan safety state")
	}
}

func TestSystemStatsFreeMemoryFallback(t *testing.T) {
	rig := newStatsRig(t, "0")
	const info = "MemTotal: 4194304 kB\nMemFree: 524288 kB\n"
	const want = `"mem_total_mb":4096,"mem_used_mb":3584,"mem_free_mb":512,"mem_percent":88`
	rig.set("/proc/meminfo", info)
	rig.has(want)
	rig.set("/proc/meminfo", info+"MemAvailable: 0 kB\n")
	rig.has(want)
}

func TestSystemStatsAuth(t *testing.T) {
	rig := newStatsRig(t, "0")
	expired := historySignedToken(fmt.Sprintf(`{"userId":1,"username":"farmer","exp":%d}`, time.Now().UnixMilli()-1000))
	const unauthorized = `{"message":"Unauthorized"}`
	const invalid = `{"message":"Invalid token"}`
	for _, tc := range []struct {
		name, authorization string
		status              int
		body                string
	}{
		{"missing", "", 401, unauthorized},
		{"basic", "Basic abc", 401, unauthorized},
		{"one part", "Bearer abc", 401, invalid},
		{"signature", historySessionToken(t, 1, "farmer") + "x", 401, invalid},
		{"no username", historySignedToken(`{"iat":4102444800000,"userId":1}`), 401, invalid},
		{"signed null", historySignedToken(`null`), 401, unauthorized},
		{"expired", expired, 401, unauthorized},
		{"unknown account", historySessionToken(t, 99, "farmer"), 401, unauthorized},
		{"password step", issuePasswordStep(t, historyTestSecret, time.Now()), 403,
			`{"code":"password_change_required","message":"Set a new password to continue."}`},
	} {
		if w := rig.get(tc.authorization); w.Code != tc.status || w.Body.String() != tc.body {
			t.Errorf("%s: %d %s, want %d %s", tc.name, w.Code, w.Body, tc.status, tc.body)
		}
	}
	// Without scoped access any signed-in account reads the stats.
	if w := rig.get(historySessionToken(t, 2, "viewer")); w.Code != 200 {
		t.Errorf("viewer: %d %s", w.Code, w.Body)
	}
	rig.exec("UPDATE users SET disabled_at='2026-01-02' WHERE id=2")
	if w := rig.get(historySessionToken(t, 2, "viewer")); w.Code != 401 || w.Body.String() != unauthorized {
		t.Errorf("disabled: %d %s", w.Code, w.Body)
	}
}

func TestSystemStatsNoSecretCreation(t *testing.T) {
	rig := newStatsRig(t, "0")
	t.Setenv("AUTH_TOKEN_SECRET", "")
	t.Setenv("JWT_SECRET", "")
	rig.set("/data/db/placeholder", "")
	before := rig.state()
	if w := rig.get(historySessionToken(t, 1, "farmer")); w.Code != 500 {
		t.Errorf("missing secret: %d %s", w.Code, w.Body)
	}
	if !maps.Equal(before, rig.state()) {
		t.Error("failed authentication changed the image or database")
	}
}

func TestSystemStatsScopedAdmin(t *testing.T) {
	rig := newStatsRig(t, "1")
	expect := func(name string, id float64, username string, status int, message string) {
		t.Helper()
		w := rig.get(historySessionToken(t, id, username))
		if w.Code != status || status != 200 && w.Body.String() != `{"message":"`+message+`"}` {
			t.Errorf("%s: %d %s, want %d %s", name, w.Code, w.Body, status, message)
		}
	}
	expect("admin", 1, "farmer", 200, "")
	expect("viewer", 2, "viewer", 403, "Forbidden")
	expect("renamed", 1, "ghost", 401, "Unauthorized")
	rig.exec("UPDATE users SET user_uuid='' WHERE id=1")
	expect("no uuid", 1, "farmer", 401, "Unauthorized")
	rig.exec("ALTER TABLE users RENAME COLUMN role TO synthetic_role")
	expect("role read fails", 1, "farmer", 500, "authorization database read failed")
}

func TestSystemStatsRestartPending(t *testing.T) {
	rig := newStatsRig(t, "0")
	broken := func(status, detail string) string {
		return `{"restartAt":null,"reason":"gateway_identity_change","status":"` + status + `","error":"` + detail + `"}`
	}
	expect := func(name, want string) {
		t.Helper()
		got := rig.body(200)
		if !strings.Contains(got, `"restartPending":`+want+`,"fan_available"`) {
			t.Errorf("%s: %s, want restartPending %s", name, got, want)
		}
	}
	for _, tc := range []struct{ name, file, want string }{
		{"pending", `{"restartAt":"2026-01-01T00:00:00Z","reason":"link","extra":1}`,
			`{"restartAt":"2026-01-01T00:00:00Z","reason":"link"}`},
		{"default reason", `{"restartAt":"soon","reason":""}`,
			`{"restartAt":"soon","reason":"gateway_identity_change"}`},
		{"blocked", `{"restartAt":null}`,
			`{"restartAt":null,"reason":"gateway_identity_change","status":"blocked"}`},
		{"not JSON", `{`, broken("malformed", "invalid JSON")},
		{"array", `[]`, broken("malformed", "restart state must be a JSON object")},
		{"null", `null`, broken("malformed", "restart state must be a JSON object")},
		{"reason type", `{"restartAt":null,"reason":1}`, broken("malformed", "reason must be a string or null")},
		{"no time", `{}`, broken("malformed", "restartAt must be a non-empty string or null")},
		{"blank time", `{"restartAt":"  "}`, broken("malformed", "restartAt must be a non-empty string or null")},
	} {
		rig.set(statsRestartPath, tc.file)
		expect(tc.name, tc.want)
	}
	rig.remove(statsRestartPath)
	expect("absent", "null")
	rig.set(statsRestartPath+"/child", "")
	expect("directory", broken("unreadable", "EISDIR: illegal operation on a directory, read"))
}

func TestSystemStatsFanStates(t *testing.T) {
	rig := newStatsRig(t, "0")
	fan := func(value, control string) string {
		return `"fan_available":true,"fan_mode":"pwm","fan_value":` + value + `,"fan_max":255,"fan_control_mode":` + control
	}
	const none = `"fan_available":false,"fan_mode":"none","fan_value":null,"fan_max":null,"fan_control_mode":null`
	rig.set(statsZone+"policy", "user_space\n")
	rig.has(fan("75", `"manual"`))
	rig.set(statsZone+"policy", "step_wise\n")
	rig.set(statsZone+"mode", "disabled\n")
	rig.has(fan("75", `"manual"`))
	rig.remove(statsZone + "mode")
	rig.has(fan("75", "null"))
	rig.remove(statsZone + "cdev0")
	rig.set(statsHwmon+"pwm1", "unknown\n")
	rig.has(fan("null", "null"))
	rig.set(statsHwmon+"name", "cpu_thermal\n")
	rig.has(none)
	const chip = "/sys/class/pwm/pwmchip2/pwm3/"
	rig.set(chip+"period", "1000")
	rig.has(fan("null", "null"))
	rig.set(chip+"duty_cycle", "250")
	before := rig.state()
	rig.has(fan("191", "null"))
	if !maps.Equal(before, rig.state()) {
		t.Error("raw fan read changed the image or database")
	}
	rig.b.fan.sysfs = ""
	rig.has(none)
}

func TestSystemStatsReadsTheFanUnderItsMutex(t *testing.T) {
	rig := newStatsRig(t, "0")
	authorization := historySessionToken(t, 1, "farmer")
	rig.b.fan.mu.Lock()
	done := make(chan int, 1)
	go func() { done <- rig.get(authorization).Code }()
	select {
	case code := <-done:
		t.Errorf("answered %d while the fan was locked", code)
		rig.b.fan.mu.Unlock()
	case <-time.After(200 * time.Millisecond):
		rig.b.fan.mu.Unlock()
		if code := <-done; code != 200 {
			t.Errorf("status = %d", code)
		}
	}
}

func TestSystemStatsReadFailures(t *testing.T) {
	rig := newStatsRig(t, "0")
	fails := func(message string) {
		t.Helper()
		want := `{"error":"` + message + `",` + statsDatabaseJSON + "}"
		if got := rig.body(500); got != want {
			t.Errorf("body = %s, want %s", got, want)
		}
	}
	rig.remove("/proc/stat")
	rig.has(`"cpu_count":0,`)
	rig.set(statsZone+"temp", "n/a\n")
	rig.has(`{"cpu_temp_c":null,`)
	rig.set("/proc/meminfo", "MemTotal: 4194304 kB\n")
	fails("unexpected content in /proc/meminfo")
	rig.set("/proc/loadavg", "0.1 x\n")
	fails("unexpected content in /proc/loadavg")
	rig.remove("/proc/loadavg")
	fails("ENOENT: no such file or directory, open '/proc/loadavg'")
	// The temperature is read first, as in the flow.
	rig.remove(statsZone + "temp")
	fails("ENOENT: no such file or directory, open '/sys/class/thermal/thermal_zone0/temp'")
}
