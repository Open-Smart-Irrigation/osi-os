package main

// Every sysfs tree here is a temporary directory; nothing reads or writes the
// host's /sys. Cases follow scripts/test-fan-thermal-control.js at 72aa4f0b,
// without its kernel governor model.

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"osi-edge/internal/auth"
	"osi-edge/internal/jsvalue"
)

const (
	fanSecret  = "synthetic-fan-secret"
	fanHwmon   = "class/hwmon/hwmon2/"
	fanZoneDir = "class/thermal/thermal_zone0/"

	fanPolicyManual = fanZoneDir + "policy=user_space"
	fanPolicyKernel = fanZoneDir + "policy=step_wise"
	fanModeEnabled  = fanZoneDir + "mode=enabled"
	fanEnable       = fanHwmon + "pwm1_enable=1"
	fanPWM          = fanHwmon + "pwm1="
)

type fanRig struct {
	t      *testing.T
	b      *backend
	writes []string
	// fail makes a write return an error without changing the file.
	fail func(write string) bool
}

// newFanRig is a Pi 5 on a user_space kernel with the fan under kernel control.
func newFanRig(t *testing.T) *fanRig {
	t.Helper()
	t.Setenv("AUTH_TOKEN_SECRET", fanSecret)
	t.Setenv("OSI_SCOPED_ACCESS", "0")
	root := t.TempDir()
	rig := &fanRig{t: t, b: &backend{}}
	db, err := openDB(copySeed(t, t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	rig.b.db = db
	if _, err := db.Exec(`INSERT INTO users(id,username,password_hash,created_at,role,user_uuid) VALUES
		(1,'grower','synthetic-unused','2026-01-01','admin','fan-admin'),
		(2,'viewer','synthetic-unused','2026-01-01','viewer','fan-viewer')`); err != nil {
		t.Fatal(err)
	}
	rig.b.fan.sysfs = root
	rig.b.fan.write = func(path, value string) error {
		relative, err := filepath.Rel(root, path)
		if err != nil || strings.HasPrefix(relative, "..") {
			t.Fatalf("write outside the synthetic sysfs: %s", path)
		}
		write := filepath.ToSlash(relative) + "=" + value
		rig.writes = append(rig.writes, write)
		if rig.fail != nil && rig.fail(write) {
			return errors.New("synthetic EIO")
		}
		return os.WriteFile(path, []byte(value), 0o600)
	}
	for name, value := range map[string]string{
		"class/hwmon/hwmon0/name":            "cpu_thermal",
		fanHwmon + "name":                    "pwmfan",
		fanHwmon + "pwm1":                    "0",
		fanHwmon + "pwm1_enable":             "1",
		fanZoneDir + "mode":                  "enabled",
		fanZoneDir + "policy":                "step_wise",
		fanZoneDir + "available_policies":    "step_wise user_space ",
		fanZoneDir + "temp":                  "35850",
		fanZoneDir + "cdev0/type":            "pwm-fan",
		"class/thermal/cooling_device0/type": "pwm-fan",
	} {
		rig.set(name, value)
	}
	t.Cleanup(func() {
		if slices.Contains(rig.writes, fanZoneDir+"mode=disabled") {
			t.Error("a thermal zone must never be written mode=disabled")
		}
	})
	return rig
}

func (rig *fanRig) path(name string) string { return filepath.Join(rig.b.fan.sysfs, name) }

func (rig *fanRig) set(name, value string) {
	rig.t.Helper()
	if err := os.MkdirAll(filepath.Dir(rig.path(name)), 0o700); err != nil {
		rig.t.Error(err)
	}
	if err := os.WriteFile(rig.path(name), []byte(value+"\n"), 0o600); err != nil {
		rig.t.Error(err)
	}
}

func (rig *fanRig) remove(name string) {
	rig.t.Helper()
	if err := os.RemoveAll(rig.path(name)); err != nil {
		rig.t.Fatal(err)
	}
}

func (rig *fanRig) manual(temperature string) {
	rig.set(fanZoneDir+"policy", "user_space")
	rig.set(fanHwmon+"pwm1", "75")
	rig.set(fanZoneDir+"temp", temperature)
}

func (rig *fanRig) wrote(want ...string) {
	rig.t.Helper()
	if !slices.Equal(rig.writes, want) {
		rig.t.Errorf("writes = %q, want %q", rig.writes, want)
	}
	rig.writes = nil
}

func (rig *fanRig) token(id float64, username string) string {
	rig.t.Helper()
	issued, err := auth.Issue(fanSecret, jsvalue.Num(id), jsvalue.Str(username), jsvalue.Obj(), testSessionIssuedAt())
	if err != nil {
		rig.t.Fatal(err)
	}
	return "Bearer " + issued
}

func (rig *fanRig) post(authorization, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, "/api/system/fan", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Authorization", authorization)
	w := httptest.NewRecorder()
	rig.b.ServeHTTP(w, r)
	return w
}

func (rig *fanRig) expect(body string, status int, want string) {
	rig.t.Helper()
	w := rig.post(rig.token(1, "grower"), body)
	if w.Code != status || w.Body.String() != want {
		rig.t.Errorf("POST %s = %d %s, want %d %s", body, w.Code, w.Body, status, want)
	}
}

const fanGone = `{"error":"Fan control not available on this device"}`

func TestSystemFanManualThenAuto(t *testing.T) {
	rig := newFanRig(t)
	rig.expect(`{"speed":127.5}`, 200, `{"speed":128,"success":true,"fan_value":128,"fan_control_mode":"manual","requested_by":"grower"}`)
	rig.wrote(fanPolicyManual, fanEnable, fanPWM+"128")
	rig.expect(`{"speed":0}`, 200, `{"speed":0,"success":true,"fan_value":0,"fan_control_mode":"auto","requested_by":"grower"}`)
	rig.wrote(fanPWM+"0", fanPolicyKernel)
	rig.expect(`{"speed":0}`, 200, `{"speed":0,"success":true,"fan_value":0,"fan_control_mode":"auto","requested_by":"grower"}`)
	rig.wrote()

	// 45.0 C is warm: the hand-back leaves the fan running.
	rig.manual("45000")
	rig.expect(`{"speed":0}`, 200, `{"speed":0,"success":true,"fan_value":255,"fan_control_mode":"auto","requested_by":"grower"}`)
	rig.wrote(fanPWM+"255", fanPolicyKernel)
}

func TestSystemFanAuthAndValidation(t *testing.T) {
	rig := newFanRig(t)
	for _, c := range []struct{ header, want string }{
		{"", `{"error":"Unauthorized"}`},
		{"Bearer nonsense", `{"error":"Invalid token"}`},
	} {
		w := rig.post(c.header, `{"speed":1}`)
		if w.Code != 401 || w.Body.String() != c.want || w.Header().Get("Access-Control-Allow-Origin") != "*" {
			t.Errorf("authorization %q = %d %s", c.header, w.Code, w.Body)
		}
	}
	for _, body := range []string{`{}`, `[]`, `{"speed":"128"}`, `{"speed":null}`, `{"speed":-1}`, `{"speed":255.4}`, `{"speed":1e400}`} {
		rig.expect(body, 400, `{"error":"Provide speed: 0-255"}`)
	}
	rig.wrote()
}

func TestSystemFanScopedRole(t *testing.T) {
	rig := newFanRig(t)
	t.Setenv("OSI_SCOPED_ACCESS", "1")
	for _, c := range []struct {
		id     float64
		name   string
		status int
		want   string
	}{
		{2, "viewer", 403, `{"error":"Forbidden"}`},
		{3, "nobody", 401, unauthorizedResponse},
	} {
		w := rig.post(rig.token(c.id, c.name), `{"speed":75}`)
		if w.Code != c.status || w.Body.String() != c.want {
			t.Errorf("%s = %d %s", c.name, w.Code, w.Body)
		}
	}
	rig.wrote()
	rig.expect(`{"speed":75}`, 200, `{"speed":75,"success":true,"fan_value":75,"fan_control_mode":"manual","requested_by":"grower"}`)
}

func TestSystemFanThermalLimit(t *testing.T) {
	rig := newFanRig(t)
	rig.set(fanZoneDir+"temp", "75000")
	rig.expect(`{"speed":75}`, 409, `{"error":"CPU at 75.0 C; kernel thermal control retained at 75 C and above"}`)
	rig.set(fanZoneDir+"temp", "75250")
	rig.expect(`{"speed":75}`, 409, `{"error":"CPU at 75.3 C; kernel thermal control retained at 75 C and above"}`)
	for _, unreadable := range []string{"", "nan"} {
		rig.set(fanZoneDir+"temp", unreadable)
		rig.expect(`{"speed":75}`, 409, `{"error":"CPU temperature unreadable; kernel thermal control retained"}`)
	}
	rig.remove(fanZoneDir + "temp")
	rig.expect(`{"speed":75}`, 409, `{"error":"CPU temperature unreadable; kernel thermal control retained"}`)
	rig.wrote()

	rig.manual("76000")
	rig.expect(`{"speed":75}`, 409, `{"error":"CPU at 76.0 C; kernel thermal control retained at 75 C and above"}`)
	rig.wrote(fanPWM+"255", fanPolicyKernel)

	rig.set(fanZoneDir+"temp", "74999")
	rig.expect(`{"speed":255}`, 200, `{"speed":255,"success":true,"fan_value":255,"fan_control_mode":"manual","requested_by":"grower"}`)
}

func TestSystemFanUnavailable(t *testing.T) {
	for _, c := range []struct {
		name    string
		prepare func(*fanRig)
	}{
		{"no sysfs root", func(rig *fanRig) { rig.b.fan.sysfs = "" }},
		{"no fan", func(rig *fanRig) { rig.remove(fanHwmon) }},
		{"raw pwm only", func(rig *fanRig) {
			rig.remove(fanHwmon)
			rig.set("class/pwm/pwmchip2/export", "")
		}},
		{"unbound fan", func(rig *fanRig) { rig.remove(fanZoneDir + "cdev0") }},
		{"no thermal class", func(rig *fanRig) { rig.remove("class/thermal") }},
		{"unreadable cooling type", func(rig *fanRig) { rig.remove(fanZoneDir + "cdev0/type") }},
	} {
		t.Run(c.name, func(t *testing.T) {
			rig := newFanRig(t)
			c.prepare(rig)
			rig.expect(`{"speed":128}`, 503, fanGone)
			rig.expect(`{"speed":0}`, 503, fanGone)
			rig.wrote()
		})
	}
}

func TestSystemFanUnsupportedKernel(t *testing.T) {
	rig := newFanRig(t)
	rig.set(fanZoneDir+"available_policies", "step_wise ")
	const refusal = `{"error":"manual fan speed needs the user_space thermal governor, which this kernel does not provide; kernel thermal control retained"}`
	rig.expect(`{"speed":128}`, 503, refusal)
	rig.expect(`{"speed":0}`, 200, `{"speed":0,"success":true,"fan_value":0,"fan_control_mode":"auto","requested_by":"grower"}`)
	rig.wrote()
	rig.set(fanZoneDir+"mode", "disabled")
	rig.expect(`{"speed":128}`, 503, refusal)
	rig.wrote(fanPWM+"0", fanModeEnabled)

	rig.set(fanZoneDir+"available_policies", "step_wise user_space")
	rig.set(fanZoneDir+"mode", "disabled")
	rig.expect(`{"speed":128}`, 503, `{"error":"kernel thermal zone must be enabled before manual fan control; retry after recovery"}`)
	rig.wrote(fanPWM+"0", fanModeEnabled)
}

func TestSystemFanFailedWriteHandsBack(t *testing.T) {
	for _, failing := range []string{fanPolicyManual, fanEnable, fanPWM + "128"} {
		rig := newFanRig(t)
		rig.fail = func(write string) bool { return write == failing }
		rig.expect(`{"speed":128}`, 503, fanGone)
		if got := readSysfs(rig.path(fanZoneDir + "policy")); got != "step_wise" {
			t.Errorf("%s: policy = %q", failing, got)
		}
		if failing == fanPolicyManual && slices.Contains(rig.writes, fanEnable) {
			t.Errorf("pwm1_enable after a failed takeover: %q", rig.writes)
		}
	}
}

func TestSystemFanRestoreFailureIsRetried(t *testing.T) {
	rig := newFanRig(t)
	if err := rig.b.fan.enforceThermalSafety(); err != nil {
		t.Fatal(err) // spends the startup restore
	}
	rig.fail = func(write string) bool {
		return strings.HasPrefix(write, fanPWM) || write == fanPolicyKernel
	}
	w := rig.post(rig.token(1, "grower"), `{"speed":128}`)
	if w.Code != 500 || !strings.HasPrefix(w.Body.String(), `{"error":"kernel thermal control could not be restored (`) {
		t.Fatalf("failed rollback = %d %s", w.Code, w.Body)
	}
	if err := rig.b.fan.enforceThermalSafety(); err == nil {
		t.Fatal("an unrestored zone was reported as restored")
	}
	rig.fail = nil
	if err := rig.b.fan.enforceThermalSafety(); err != nil {
		t.Fatal(err)
	}
	if got := readSysfs(rig.path(fanZoneDir + "policy")); got != "step_wise" {
		t.Errorf("policy = %q after the retry on a cool CPU", got)
	}
}

func TestSystemFanSafetyTick(t *testing.T) {
	rig := newFanRig(t)
	tick := func() {
		t.Helper()
		if err := rig.b.tick(t.Context(), "fan-thermal-safety"); err != nil {
			t.Fatal(err)
		}
	}
	// The first tick cancels a carried-over speed even on a cool CPU.
	rig.manual("40000")
	tick()
	rig.wrote(fanPWM+"0", fanPolicyKernel)
	rig.manual("74999")
	tick()
	rig.wrote()
	for _, temperature := range []string{"75000", "101000"} {
		rig.manual(temperature)
		tick()
		rig.wrote(fanPWM+"255", fanPolicyKernel)
	}
	rig.manual("40000")
	rig.remove(fanZoneDir + "temp")
	tick()
	rig.wrote(fanPWM+"255", fanPolicyKernel)

	// A failed pwm1 write does not stop the zone restore.
	rig.manual("90000")
	rig.fail = func(write string) bool { return strings.HasPrefix(write, fanPWM) }
	tick()
	rig.wrote(fanPWM+"255", fanPolicyKernel)
	rig.fail = nil

	// Kernel control is left alone at any temperature.
	rig.set(fanZoneDir+"temp", "99000")
	tick()
	rig.wrote()
}

func TestSystemFanSafetyTickKeepsAnEarlierRequest(t *testing.T) {
	rig := newFanRig(t)
	rig.expect(`{"speed":75}`, 200, `{"speed":75,"success":true,"fan_value":75,"fan_control_mode":"manual","requested_by":"grower"}`)
	rig.writes = nil
	if err := rig.b.fan.enforceThermalSafety(); err != nil {
		t.Fatal(err)
	}
	rig.wrote()
}

// Accepted difference from 0.9 (edge/DELTAS.md), which reads "" as 0 C.
func TestSystemFanEmptyTemperatureHandsBack(t *testing.T) {
	rig := newFanRig(t)
	if err := rig.b.fan.enforceThermalSafety(); err != nil {
		t.Fatal(err)
	}
	rig.manual("")
	if err := rig.b.tick(t.Context(), "fan-thermal-safety"); err != nil {
		t.Fatal(err)
	}
	rig.wrote(fanPWM+"255", fanPolicyKernel)
}

// Accepted difference from 0.9 (edge/DELTAS.md), whose first tick hands any
// manual speed back. Go did that at the start, so a speed set by another
// program before the first tick stays while the CPU is cool.
func TestSystemFanManualAfterStartHandsBack(t *testing.T) {
	for name, sensor := range map[string]func(*fanRig){
		"75 C":       func(rig *fanRig) { rig.set(fanZoneDir+"temp", "75000") },
		"unreadable": func(rig *fanRig) { rig.remove(fanZoneDir + "temp") },
	} {
		t.Run(name, func(t *testing.T) {
			rig := newFanRig(t)
			tick := func() {
				t.Helper()
				if err := rig.b.tick(t.Context(), "fan-thermal-safety"); err != nil {
					t.Fatal(err)
				}
			}
			// The call runActive makes before anything else can run.
			if err := rig.b.fan.enforceThermalSafety(); err != nil {
				t.Fatal(err)
			}
			rig.manual("55000")
			tick()
			rig.wrote()
			sensor(rig)
			tick()
			rig.wrote(fanPWM+"255", fanPolicyKernel)
		})
	}
}

func TestSystemFanSafetyTickFailsSafe(t *testing.T) {
	// A directory in place of mode can be neither read nor written.
	rig := newFanRig(t)
	rig.remove(fanZoneDir + "mode")
	rig.set(fanZoneDir+"mode/blocked", "")
	if err := rig.b.fan.enforceThermalSafety(); err == nil || !strings.Contains(err.Error(), "thermal control state unreadable") {
		t.Errorf("unreadable mode: %v", err)
	}
	rig.wrote(fanPWM+"0", fanModeEnabled)

	rig = newFanRig(t)
	rig.b.fan.settled = true
	rig.remove("class/thermal")
	if err := rig.b.fan.enforceThermalSafety(); err == nil || rig.b.fan.settled {
		t.Errorf("enumeration failure: err %v, settled %v", err, rig.b.fan.settled)
	}
	rig.wrote()

	// A recovered scan must restore even if the CPU has cooled.
	rig.set(fanZoneDir+"mode", "enabled")
	rig.set(fanZoneDir+"cdev0/type", "pwm-fan")
	rig.manual("40000")
	if err := rig.b.fan.enforceThermalSafety(); err != nil {
		t.Fatal(err)
	}
	rig.wrote(fanPWM+"0", fanPolicyKernel)

	// The same recovery is required after a lookup failure in the HTTP path.
	rig.manual("40000")
	rig.remove(fanZoneDir + "cdev0/type")
	rig.expect(`{"speed":0}`, 503, fanGone)
	rig.wrote()
	rig.set(fanZoneDir+"cdev0/type", "pwm-fan")
	if err := rig.b.fan.enforceThermalSafety(); err != nil {
		t.Fatal(err)
	}
	rig.wrote(fanPWM+"0", fanPolicyKernel)

	// A gateway without the fan or a thermal class is quiet.
	rig.remove("class/thermal")
	rig.remove(fanHwmon)
	if err := rig.b.fan.enforceThermalSafety(); err != nil {
		t.Errorf("no fan: %v", err)
	}
	if err := (&backend{}).fanSafetyTick(t.Context()); err != nil {
		t.Errorf("no sysfs root: %v", err)
	}
	rig.wrote()
}

func TestSystemFanShutdownHandsBackAndRefuses(t *testing.T) {
	rig := newFanRig(t)
	rig.expect(`{"speed":75}`, 200, `{"speed":75,"success":true,"fan_value":75,"fan_control_mode":"manual","requested_by":"grower"}`)
	rig.writes = nil
	// Settled and cool: the safety tick would keep this speed.
	if err := rig.b.fan.shutdown(); err != nil {
		t.Fatal(err)
	}
	rig.wrote(fanPWM+"0", fanPolicyKernel)
	rig.expect(`{"speed":128}`, 503, fanGone)
	rig.expect(`{"speed":0}`, 503, fanGone)
	if err := rig.b.fan.enforceThermalSafety(); err != nil {
		t.Fatal(err)
	}
	rig.wrote()
}

func TestSystemFanShutdownWaitsForAWriteInFlight(t *testing.T) {
	rig := newFanRig(t)
	entered, release := make(chan struct{}), make(chan struct{})
	rig.fail = func(write string) bool {
		if write == fanPWM+"128" {
			close(entered)
			<-release
		}
		return false
	}
	authorization := rig.token(1, "grower")
	posted := make(chan *httptest.ResponseRecorder, 1)
	go func() { posted <- rig.post(authorization, `{"speed":128}`) }()
	select {
	case <-entered:
	case w := <-posted:
		t.Fatalf("request ended before its pwm1 write: %d %s", w.Code, w.Body)
	}
	stopped := make(chan error, 1)
	go func() { stopped <- rig.b.fan.shutdown() }()
	select {
	case err := <-stopped:
		t.Errorf("shutdown did not wait for the write in flight: %v", err)
		stopped <- err
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	if w := <-posted; w.Code != 200 {
		t.Errorf("request in flight = %d %s", w.Code, w.Body)
	}
	if err := <-stopped; err != nil {
		t.Fatal(err)
	}
	rig.wrote(fanPolicyManual, fanEnable, fanPWM+"128", fanPWM+"0", fanPolicyKernel)
}

func TestSystemFanShutdownFailureIsRetried(t *testing.T) {
	rig := newFanRig(t)
	rig.expect(`{"speed":75}`, 200, `{"speed":75,"success":true,"fan_value":75,"fan_control_mode":"manual","requested_by":"grower"}`)
	rig.fail = func(write string) bool { return write == fanPolicyKernel }
	if err := rig.b.fan.shutdown(); err == nil {
		t.Fatal("an unrestored zone was reported as restored")
	}
	rig.fail = nil
	rig.expect(`{"speed":128}`, 503, fanGone)
	rig.writes = nil
	if err := rig.b.fan.enforceThermalSafety(); err != nil {
		t.Fatal(err)
	}
	rig.wrote(fanPWM+"0", fanPolicyKernel)
}

func TestSystemFanShutdownWithoutAFan(t *testing.T) {
	if err := (&fanControl{}).shutdown(); err != nil {
		t.Errorf("no sysfs root: %v", err)
	}
	rig := newFanRig(t)
	rig.remove("class/thermal")
	rig.remove(fanHwmon)
	if err := rig.b.fan.shutdown(); err != nil {
		t.Errorf("no fan: %v", err)
	}
	rig.expect(`{"speed":128}`, 503, fanGone)
	rig.wrote()
}

// farmFanFixture is a farm boot fixture whose synthetic sysfs, under its data
// root, holds the manual speed an earlier process left on a cool CPU.
func farmFanFixture(t *testing.T) *fanRig {
	t.Helper()
	farmBootInject(t)
	root, _ := farmBootFixture(t, false)
	rig := &fanRig{t: t, b: &backend{}}
	rig.b.fan.sysfs = runtimeFanRoot(false)
	if rig.b.fan.sysfs != filepath.Join(root, "sys") {
		t.Fatalf("fan root %q is outside the fixture", rig.b.fan.sysfs)
	}
	for name, value := range map[string]string{
		fanHwmon + "name":                 "pwmfan",
		fanHwmon + "pwm1_enable":          "1",
		fanZoneDir + "mode":               "enabled",
		fanZoneDir + "available_policies": "step_wise user_space ",
		fanZoneDir + "cdev0/type":         "pwm-fan",
	} {
		rig.set(name, value)
	}
	rig.manual("40000")
	return rig
}

func (rig *fanRig) kernelControls(when string) {
	rig.t.Helper()
	policy, pwm := readSysfs(rig.path(fanZoneDir+"policy")), readSysfs(rig.path(fanHwmon+"pwm1"))
	if policy != "step_wise" || pwm != "0" {
		rig.t.Errorf("%s: policy %q, pwm1 %q", when, policy, pwm)
	}
}

func TestSystemFanRunActiveRestoresWhenTheBrokerFails(t *testing.T) {
	rig := farmFanFixture(t)
	// Refused from its scheme alone; nothing is dialled.
	t.Setenv("OSI_EDGE_MQTT_URL", "ssl://broker.invalid:1")
	err := farmBootRun(t)
	if err == nil || !strings.HasPrefix(err.Error(), "local MQTT:") {
		t.Fatalf("runActive = %v, want the broker error", err)
	}
	rig.kernelControls("after the failed start")
}

func TestSystemFanRunActiveRestoresAtBothBoundaries(t *testing.T) {
	rig := farmFanFixture(t)
	t.Setenv("OSI_EDGE_MQTT_URL", "tcp://broker.invalid:1")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var once sync.Once
	// The check before the dial refuses it, so no socket is opened.
	err := runActive(ctx, func() error {
		once.Do(func() {
			rig.kernelControls("before the first MQTT dial")
			rig.manual("40000")
			cancel()
		})
		return errors.New("synthetic: no dial")
	})
	if err != nil || !errors.Is(ctx.Err(), context.Canceled) {
		t.Fatalf("runActive = %v with context %v, want the stop from the dial check", err, ctx.Err())
	}
	rig.kernelControls("after the orderly stop")
}

func TestSystemFanRuntimeWiring(t *testing.T) {
	timer := timers["fan-thermal-safety"]
	if timer == nil || timer.period != time.Minute || timer.boot != 5*time.Second {
		t.Fatalf("safety timer = %+v", timer)
	}
	// Path arithmetic only: no root is opened.
	root := t.TempDir()
	for _, c := range []struct {
		dataRoot string
		hooks    bool
		want     string
	}{
		{"", false, "/sys"},
		{"", true, ""},
		{root, false, filepath.Join(root, "sys")},
		{root, true, filepath.Join(root, "sys")},
	} {
		t.Setenv("OSI_EDGE_DATA_ROOT", c.dataRoot)
		if got := runtimeFanRoot(c.hooks); got != c.want {
			t.Errorf("runtimeFanRoot(%v) with data root %q = %q, want %q", c.hooks, c.dataRoot, got, c.want)
		}
	}
}
