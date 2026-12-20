package main

// Manual fan control, Pi 5 Path A: sys-fan-fn and osi-health-helper
// applyFanSpeed/enforceThermalSafety at 72aa4f0b. A manual speed takes the
// pwm-fan thermal zone out of the step_wise governor only through policy
// user_space, so the zone stays enabled and its critical trip keeps acting;
// mode "disabled" is never written. Every hand-back sets pwm1 first. No safety
// tick outlives the process, so it also hands back when it starts and stops.
//
// Unlike the helper, there is no raw pwmchip2 path and no write to a pwmfan
// that no thermal zone is bound to: both answer 503.

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"osi-edge/internal/auth"
	"osi-edge/internal/httpbody"
	"osi-edge/internal/jsvalue"
)

const (
	fanRestoreC = 75.0 // at and above: no manual speed
	fanIdleC    = 45.0 // below: a hand-back may leave pwm1 at 0
	fanSafePWM  = "255"
)

var thermalZoneName = regexp.MustCompile(`^thermal_zone\d+$`)
var coolingDeviceName = regexp.MustCompile(`^cdev\d+$`)

func init() {
	register("POST", "/api/system/fan", (*backend).postSystemFan)
	// Gateway Health Sample Tick: the thermal safety call, then the sample
	// (gateway_health.go).
	registerTimer("fan-thermal-safety", time.Minute, 5*time.Second, (*backend).gatewayHealthSampleTick)
}

type fanControl struct {
	// sysfs is the sysfs root. Empty, the zero value, means no fan hardware,
	// so a backend that does not name a root never touches the host's.
	sysfs string
	// write replaces os.WriteFile in tests.
	write func(path, value string) error

	mu sync.Mutex
	// settled is false until this process has seen or restored kernel control,
	// or accepted a manual speed, and again after a failed hand-back. While it
	// is false the safety tick cancels a manual speed at any temperature.
	settled bool
	// stopped refuses every further request.
	stopped bool
}

// runtimeFanRoot follows the data root. A test-hooks run without one is not
// given the host's sysfs.
func runtimeFanRoot(testHooks bool) string {
	if testHooks && os.Getenv("OSI_EDGE_DATA_ROOT") == "" {
		return ""
	}
	return imagePath("/sys")
}

type fanProblem struct {
	status  int
	message string
	// cause is the health helper's own error text where the route answers
	// the generic message. The cloud SET_FAN ACK carries it, as 0.9 does
	// (command-routing.js:245-258 sends e.message).
	cause string
}

var fanUnavailable = &fanProblem{status: 503, message: "Fan control not available on this device"}

// unavailable is the route's generic answer with the helper's text.
func unavailable(cause string) *fanProblem {
	return &fanProblem{status: fanUnavailable.status, message: fanUnavailable.message, cause: cause}
}

// ackText is the text 0.9 puts in a SET_FAN ACK.
func (p *fanProblem) ackText() string {
	if p.cause != "" {
		return p.cause
	}
	return p.message
}

type fanReading struct {
	value   jsvalue.Value // 0-255, or null when pwm1 cannot be read
	control jsvalue.Value // "auto", "manual", or null when unobservable
}

type fanZone struct {
	path, mode, policy string // "" is unreadable
	userSpace          bool   // the kernel lists the user_space governor
}

func (z fanZone) state() string {
	switch {
	case z.mode == "" || z.policy == "":
		return "unknown"
	case z.mode == "disabled" || z.policy == "user_space":
		return "manual"
	case z.mode == "enabled":
		return "auto"
	}
	return "unknown"
}

func readSysfs(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

func (f *fanControl) writeSysfs(path, value string) error {
	if f.write != nil {
		return f.write(path, value)
	}
	return os.WriteFile(path, []byte(value), 0o644)
}

// hwmon is the pwmfan hwmon directory, or "".
func (f *fanControl) hwmon() string {
	root := filepath.Join(f.sysfs, "class/hwmon")
	entries, err := os.ReadDir(root)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			log.Printf("fan: hwmon enumeration failed: %v", err)
		}
		return ""
	}
	for _, entry := range entries {
		path := filepath.Join(root, entry.Name())
		name, err := os.ReadFile(filepath.Join(path, "name"))
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				log.Printf("fan: hwmon name read failed: %v", err)
			}
			continue
		}
		if strings.TrimSpace(string(name)) == "pwmfan" {
			return path
		}
	}
	return ""
}

// zone is the thermal zone whose cooling device is the pwm-fan. No zone and no
// error means a complete scan found the fan unbound.
func (f *fanControl) zone() (*fanZone, error) {
	root := filepath.Join(f.sysfs, "class/thermal")
	zones, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	var incomplete error
	for _, zone := range zones {
		if !thermalZoneName.MatchString(zone.Name()) {
			continue
		}
		path := filepath.Join(root, zone.Name())
		entries, err := os.ReadDir(path)
		if err != nil {
			incomplete = err
			continue
		}
		for _, entry := range entries {
			if !coolingDeviceName.MatchString(entry.Name()) {
				continue
			}
			typePath := filepath.Join(path, entry.Name(), "type")
			kind := readSysfs(typePath)
			if kind == "" {
				incomplete = fmt.Errorf("cannot read %s", typePath)
			}
			if kind != "pwm-fan" {
				continue
			}
			available := strings.Fields(readSysfs(filepath.Join(path, "available_policies")))
			found := &fanZone{path: path, mode: readSysfs(filepath.Join(path, "mode")), policy: readSysfs(filepath.Join(path, "policy"))}
			for _, policy := range available {
				found.userSpace = found.userSpace || policy == "user_space"
			}
			return found, nil
		}
	}
	return nil, incomplete
}

func (z fanZone) temperature() (celsius float64, ok bool) {
	milli, err := strconv.ParseFloat(readSysfs(filepath.Join(z.path, "temp")), 64)
	if err != nil || math.IsNaN(milli) || math.IsInf(milli, 0) {
		return 0, false
	}
	return milli / 1000, true
}

// handBack returns zone to the kernel. pwm1 is set first, to 0 only when the
// CPU is known to be idle: the governor writes it again only when a trip target
// changes. A failed pwm1 write is pwmErr and does not stop the zone restore;
// err means kernel control is not confirmed.
func (f *fanControl) handBack(hwmon string, zone fanZone) (pwmErr, err error) {
	if hwmon != "" {
		pwm := fanSafePWM
		if celsius, ok := zone.temperature(); ok && celsius < fanIdleC {
			pwm = "0"
		}
		path := filepath.Join(hwmon, "pwm1")
		pwmErr = f.writeSysfs(path, pwm)
		if pwmErr == nil && zone.policy == "user_space" && readSysfs(path) != pwm {
			pwmErr = errors.New("PWM hand-back could not be confirmed")
		}
	}

	policyPath, modePath := filepath.Join(zone.path, "policy"), filepath.Join(zone.path, "mode")
	var problems []string
	if zone.policy == "user_space" || zone.policy == "" {
		if err := f.writeSysfs(policyPath, "step_wise"); err != nil {
			problems = append(problems, "policy: "+err.Error())
		}
	}
	if zone.mode != "enabled" {
		if err := f.writeSysfs(modePath, "enabled"); err != nil {
			problems = append(problems, "mode: "+err.Error())
		}
	}
	if mode := readSysfs(modePath); mode != "enabled" {
		if mode == "" {
			mode = "unreadable"
		}
		problems = append(problems, "mode reads "+mode)
	}
	switch readSysfs(policyPath) {
	case "":
		problems = append(problems, "policy reads unreadable")
	case "user_space":
		problems = append(problems, "policy still user_space")
	}
	if len(problems) > 0 {
		f.settled = false
		err = fmt.Errorf("kernel thermal control could not be restored (%s)", strings.Join(problems, "; "))
	}
	return pwmErr, err
}

// apply sets speed 0-255; 0 is Auto, the kernel controls the fan.
func (f *fanControl) apply(speed int) (fanReading, *fanProblem) {
	if f.sysfs == "" {
		return fanReading{}, unavailable("fan hardware not found")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.stopped {
		return fanReading{}, fanUnavailable
	}
	hwmon := f.hwmon()
	if hwmon == "" {
		return fanReading{}, unavailable("fan hardware not found")
	}
	zone, err := f.zone()
	if err != nil {
		f.settled = false
		log.Printf("Fan Control: thermal zone lookup failed: %v", err)
		return fanReading{}, unavailable("thermal zone lookup failed")
	}
	if zone == nil {
		log.Print("Fan Control: no thermal zone is bound to the fan")
		return fanReading{}, fanUnavailable
	}
	// restore hands zone back; a restore that fails replaces the answer.
	restore := func(target fanZone) (pwmFailed error, problem *fanProblem) {
		pwmErr, err := f.handBack(hwmon, target)
		if pwmErr != nil {
			log.Printf("Fan Control: PWM hand-back failed: %v", pwmErr)
		}
		if err != nil {
			log.Printf("Fan Control: %v", err)
			return pwmErr, &fanProblem{status: 500, message: err.Error()}
		}
		return pwmErr, nil
	}
	// refuse keeps a fan the kernel controls untouched.
	refuse := func(status int, message string) (fanReading, *fanProblem) {
		if zone.state() != "auto" {
			if _, problem := restore(*zone); problem != nil {
				return fanReading{}, problem
			}
		}
		return fanReading{}, &fanProblem{status: status, message: message}
	}

	if speed == 0 {
		if zone.state() != "auto" {
			pwmFailed, problem := restore(*zone)
			if problem != nil {
				return fanReading{}, problem
			}
			if pwmFailed != nil {
				return fanReading{}, unavailable(pwmFailed.Error())
			}
		}
		return f.reading(hwmon), nil
	}

	if !zone.userSpace {
		return refuse(503, "manual fan speed needs the user_space thermal governor, which this kernel does not provide; kernel thermal control retained")
	}
	if zone.mode != "enabled" {
		// Handed back even when the zone reads as "unknown".
		if _, problem := restore(*zone); problem != nil {
			return fanReading{}, problem
		}
		return fanReading{}, &fanProblem{status: 503, message: "kernel thermal zone must be enabled before manual fan control; retry after recovery"}
	}
	celsius, ok := zone.temperature()
	if !ok {
		return refuse(409, "CPU temperature unreadable; kernel thermal control retained")
	}
	if celsius >= fanRestoreC {
		return refuse(409, fmt.Sprintf("CPU at %s C; kernel thermal control retained at %.0f C and above", celsiusText(celsius), fanRestoreC))
	}

	taken := *zone
	taken.policy = "user_space"
	failed := func(cause error) (fanReading, *fanProblem) {
		log.Printf("Fan Control: %v", cause)
		if _, problem := restore(taken); problem != nil {
			return fanReading{}, problem
		}
		return fanReading{}, unavailable(cause.Error())
	}
	if zone.policy != "user_space" {
		path := filepath.Join(zone.path, "policy")
		err := f.writeSysfs(path, "user_space")
		if err == nil && readSysfs(path) != "user_space" {
			err = errors.New("policy did not read back as user_space")
		}
		if err != nil {
			return failed(err)
		}
	}
	if err := f.writeSysfs(filepath.Join(hwmon, "pwm1_enable"), "1"); err != nil {
		return failed(err)
	}
	if err := f.writeSysfs(filepath.Join(hwmon, "pwm1"), strconv.Itoa(speed)); err != nil {
		return failed(err)
	}
	// A deliberate manual speed supersedes the pending startup restore.
	f.settled = true
	return f.reading(hwmon), nil
}

// celsiusText is toFixed(1): an exact tie rounds up.
func celsiusText(celsius float64) string {
	if quarters := celsius * 4; quarters == math.Trunc(quarters) {
		celsius = math.Nextafter(celsius, math.Inf(1))
	}
	return strconv.FormatFloat(celsius, 'f', 1, 64)
}

func (f *fanControl) reading(hwmon string) fanReading {
	result := fanReading{value: jsvalue.Nil(), control: jsvalue.Nil()}
	if value, err := strconv.Atoi(readSysfs(filepath.Join(hwmon, "pwm1"))); err == nil {
		result.value = jsvalue.Num(float64(value))
	}
	if zone, err := f.zone(); err == nil && zone != nil && zone.state() != "unknown" {
		result.control = jsvalue.Str(zone.state())
	}
	return result
}

// enforceThermalSafety hands a zone outside kernel control back when the CPU is
// at fanRestoreC or above or unreadable, when this process has not yet seen it
// under kernel control, or when its mode or policy cannot be read. A manual
// speed on a cooler CPU is otherwise left alone.
func (f *fanControl) enforceThermalSafety() error {
	if f.sysfs == "" {
		return nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	hwmon := f.hwmon()
	zone, err := f.zone()
	if err != nil {
		if hwmon == "" && errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		f.settled = false
		return fmt.Errorf("thermal safety: zone lookup failed: %w", err)
	}
	if zone == nil {
		return nil
	}
	state := zone.state()
	if state == "auto" {
		f.settled = true
		return nil
	}
	celsius, ok := zone.temperature()
	hot := !ok || celsius >= fanRestoreC
	if state == "manual" && !hot && f.settled {
		return nil
	}
	reason := "manual fan speed carried over a start or a failed hand-back"
	switch {
	case f.stopped:
		reason = "backend stopping"
	case !ok:
		reason = "CPU temperature unreadable"
	case hot:
		reason = fmt.Sprintf("CPU at %s C (>= %.0f C)", celsiusText(celsius), fanRestoreC)
	case state == "unknown":
		reason = fmt.Sprintf("thermal control state unreadable (mode %q, policy %q)", zone.mode, zone.policy)
	}
	pwmErr, err := f.handBack(hwmon, *zone)
	if pwmErr != nil {
		log.Printf("Thermal safety PWM hand-back failed: %v", pwmErr)
	}
	if err != nil {
		return fmt.Errorf("thermal safety override FAILED: %s; %w", reason, err)
	}
	f.settled = true
	log.Printf("Thermal safety override: %s; kernel thermal control restored, manual fan speed cancelled", reason)
	return nil
}

// shutdown waits for a write in flight, refuses later requests and hands the
// fan back at any temperature. A failed hand-back stays unsettled, so a safety
// tick that still runs retries it.
func (f *fanControl) shutdown() error {
	f.mu.Lock()
	f.stopped, f.settled = true, false
	f.mu.Unlock()
	return f.enforceThermalSafety()
}

func (b *backend) fanSafetyTick(context.Context) error { return b.fan.enforceThermalSafety() }

func fanRespond(w http.ResponseWriter, status int, message string) {
	settingsRespond(w, status, jsvalue.Property("error", jsvalue.Str(message)))
}

// systemAdminSession is the check sys-fan-fn and sys-reboot-fn run first:
// their own verifyBearer, then with scoped access the admin role. It answers
// the request itself when ok is false.
func (b *backend) systemAdminSession(w http.ResponseWriter, r *http.Request) (session auth.Session, ok bool) {
	session, failure := auth.VerifyBearer(r.Header.Get("Authorization"), time.Now().UnixMilli(), b.authSecret)
	if failure != nil {
		status, message := failure.Status, failure.Message
		// The node answers 401 for an exception without a status code.
		if failure.Coercion {
			status = http.StatusUnauthorized
		}
		if signedNullPayload(failure) {
			status, message = http.StatusUnauthorized, nullPayloadMessage
		}
		fanRespond(w, status, message)
		return session, false
	}
	if scopedAccess() {
		if problem := b.assertSettingsAdmin(r.Context(), session); problem != nil {
			message := problem.message
			if problem.status == http.StatusForbidden {
				message = "Forbidden"
			}
			fanRespond(w, problem.status, message)
			return session, false
		}
	}
	return session, true
}

func (b *backend) postSystemFan(w http.ResponseWriter, r *http.Request, _ params, body httpbody.Body) {
	session, ok := b.systemAdminSession(w, r)
	if !ok {
		return
	}
	requested := body.Value.Get("speed")
	if requested.Kind != jsvalue.Number || requested.Num < 0 || requested.Num > 255 {
		fanRespond(w, 400, "Provide speed: 0-255")
		return
	}
	speed := int(math.Round(requested.Num))
	reading, problem := b.fan.apply(speed)
	if problem != nil {
		fanRespond(w, problem.status, problem.message)
		return
	}
	settingsRespond(w, 200,
		jsvalue.Property("speed", jsvalue.Num(float64(speed))),
		jsvalue.Property("success", jsvalue.Bool(true)),
		jsvalue.Property("fan_value", reading.value),
		jsvalue.Property("fan_control_mode", reading.control),
		jsvalue.Property("requested_by", session.Username),
	)
}
