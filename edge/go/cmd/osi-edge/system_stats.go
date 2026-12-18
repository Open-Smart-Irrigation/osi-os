package main

// GET /api/system/stats: system-stats-admin-read-guard, sys-stats-fn and
// sys-stats-database-fn at 86d3e16c. The route writes nothing to the database,
// sysfs or procfs.
//
// Differences from the flow:
//   - database is the cached start-up check (startup_health.go), without the
//     Node driver fields. A stats poll never starts a check.
//   - An unreadable load or memory reading is a 500; libuv would fall back to
//     sysinfo(2).

import (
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
	"syscall"
	"time"
	"unicode/utf16"

	"osi-edge/internal/auth"
	"osi-edge/internal/httpbody"
	"osi-edge/internal/jsnum"
	"osi-edge/internal/jsvalue"
)

const (
	statsTemperaturePath = "/sys/class/thermal/thermal_zone0/temp"
	statsRestartPath     = "/var/run/osi-identity-restart.json"
	statsRestartReason   = "gateway_identity_change"
)

var (
	statsLeadingInteger = regexp.MustCompile(`^[+-]?[0-9]+`)
	statsCPULine        = regexp.MustCompile(`(?m)^cpu[0-9]+ `)
)

func init() {
	register("GET", "/api/system/stats", (*backend).getSystemStats)
}

func (b *backend) getSystemStats(w http.ResponseWriter, r *http.Request, _ params, _ httpbody.Body) {
	refuse := func(status int, message string) {
		settingsRespond(w, status, jsvalue.Property("message", jsvalue.Str(message)))
	}
	session, failure := auth.VerifyBearer(r.Header.Get("Authorization"), time.Now().UnixMilli(), recentActuationsSecret)
	if failure != nil {
		refuse(failure.Status, failure.Message)
		return
	}
	if scopedAccess() {
		if problem := b.assertSettingsAdmin(r.Context(), session); problem != nil {
			message := problem.message
			if problem.status == http.StatusForbidden {
				message = "Forbidden"
			}
			refuse(problem.status, message)
			return
		}
	}

	status := http.StatusOK
	fields, err := b.systemStats()
	if err != nil {
		status, fields = http.StatusInternalServerError, []jsvalue.Field{jsvalue.Property("error", jsvalue.Str(err.Error()))}
	}
	// The database node runs after the stats node, on its error payload too.
	fields = append(fields, jsvalue.Property("database", b.statsDatabase()))
	settingsRespond(w, status, fields...)
}

func (b *backend) systemStats() ([]jsvalue.Field, error) {
	restart := statsRestartPending()

	temperature, err := statsRead(statsTemperaturePath)
	if err != nil {
		return nil, err
	}
	load, err := statsLoad()
	if err != nil {
		return nil, err
	}
	total, free, err := statsMemory()
	if err != nil {
		return nil, err
	}
	used := total - free
	// os.cpus() is an empty list when /proc/stat cannot be read.
	stat, err := statsRead("/proc/stat")
	if err != nil {
		log.Printf("System Stats CPU count unavailable: %v", err)
	}
	cpus := len(statsCPULine.FindAllString(stat, -1))

	available, fan := b.fan.stats()
	mode, maximum := "none", jsvalue.Nil()
	if available {
		mode, maximum = "pwm", jsvalue.Num(255)
	}

	number := func(key string, n float64) jsvalue.Field { return jsvalue.Property(key, jsvalue.Num(n)) }
	megabytes := func(bytes float64) float64 { return jsnum.Round(bytes / 1048576) }
	hundredths := func(n float64) float64 { return jsnum.Round(n*100) / 100 }
	return []jsvalue.Field{
		number("cpu_temp_c", jsnum.Round(statsParseInt(temperature)/1000*10)/10),
		number("mem_total_mb", megabytes(total)),
		number("mem_used_mb", megabytes(used)),
		number("mem_free_mb", megabytes(free)),
		number("mem_percent", jsnum.Round(used/total*100)),
		number("load_1", hundredths(load[0])),
		number("load_5", hundredths(load[1])),
		number("load_15", hundredths(load[2])),
		number("cpu_count", float64(cpus)),
		jsvalue.Property("restartPending", restart),
		jsvalue.Property("fan_available", jsvalue.Bool(available)),
		jsvalue.Property("fan_mode", jsvalue.Str(mode)),
		jsvalue.Property("fan_value", fan.value),
		jsvalue.Property("fan_max", maximum),
		jsvalue.Property("fan_control_mode", fan.control),
	}, nil
}

// stats reads the fan without writing to it or changing the safety state.
func (f *fanControl) stats() (bool, fanReading) {
	none := fanReading{value: jsvalue.Nil(), control: jsvalue.Nil()}
	if f.sysfs == "" {
		return false, none
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if hwmon := f.hwmon(); hwmon != "" {
		return true, f.reading(hwmon)
	}
	// The health helper also observes an already exported raw channel.
	// Never export it or enable raw control on the write path.
	chip := filepath.Join(f.sysfs, "class/pwm/pwmchip2")
	if _, err := os.Stat(chip); err != nil {
		return false, none
	}
	period := statsParseInt(readSysfs(filepath.Join(chip, "pwm3/period")))
	duty := statsParseInt(readSysfs(filepath.Join(chip, "pwm3/duty_cycle")))
	if period > 0 && !math.IsNaN(duty) {
		none.value = jsvalue.Num(jsnum.Round((1 - duty/period) * 255))
	}
	return true, none
}

// statsRead reads an image file. Its error is Node's, naming the image path.
func statsRead(path string) (string, error) {
	data, err := os.ReadFile(imagePath(path))
	switch {
	case err == nil:
		return jsvalue.DecodeUTF8(string(data)), nil
	case errors.Is(err, fs.ErrNotExist):
		return "", fmt.Errorf("ENOENT: no such file or directory, open '%s'", path)
	case errors.Is(err, fs.ErrPermission):
		return "", fmt.Errorf("EACCES: permission denied, open '%s'", path)
	case errors.Is(err, syscall.EISDIR):
		return "", errors.New("EISDIR: illegal operation on a directory, read")
	}
	return "", err
}

// statsParseInt is parseInt on a trimmed decimal sysfs value; NaN, which is
// null on the wire, without leading digits.
func statsParseInt(text string) float64 {
	digits := statsLeadingInteger.FindString(jsvalue.Trim(text))
	if digits == "" {
		return math.NaN()
	}
	n, _ := strconv.ParseFloat(digits, 64)
	return n
}

// statsLoad is os.loadavg().
func statsLoad() (load [3]float64, err error) {
	text, err := statsRead("/proc/loadavg")
	if err != nil {
		return load, err
	}
	fields := strings.Fields(text)
	for i := range load {
		if i >= len(fields) {
			return load, errors.New("unexpected content in /proc/loadavg")
		}
		if load[i], err = strconv.ParseFloat(fields[i], 64); err != nil {
			return load, errors.New("unexpected content in /proc/loadavg")
		}
	}
	return load, nil
}

// Node 20.18.3's libuv reads MemAvailable first. When it returns zero,
// use MemFree, the procfs equivalent of sysinfo.freeram, so a fixture
// never falls through to a host syscall.
func statsMemory() (total, free float64, err error) {
	text, err := statsRead("/proc/meminfo")
	if err != nil {
		return 0, 0, err
	}
	values := map[string]float64{}
	for _, line := range strings.Split(text, "\n") {
		if fields := strings.Fields(line); len(fields) >= 2 {
			if kilobytes, err := strconv.ParseUint(fields[1], 10, 64); err == nil {
				values[fields[0]] = float64(kilobytes) * 1024
			}
		}
	}
	total, hasTotal := values["MemTotal:"]
	free, hasFree := values["MemAvailable:"]
	if free == 0 {
		free, hasFree = values["MemFree:"]
	}
	if !hasTotal || !hasFree || total == 0 {
		return 0, 0, errors.New("unexpected content in /proc/meminfo")
	}
	return total, free, nil
}

// statsRestartPending is readRestartPending: null without the identity
// daemon's sentinel, and a public status when it cannot be used.
func statsRestartPending() jsvalue.Value {
	if _, err := os.Stat(imagePath(statsRestartPath)); err != nil {
		return jsvalue.Nil() // fs.existsSync is false for every stat error
	}
	state := func(at jsvalue.Value, reason jsvalue.Value, extra ...jsvalue.Field) jsvalue.Value {
		return jsvalue.Obj(append([]jsvalue.Field{
			jsvalue.Property("restartAt", at), jsvalue.Property("reason", reason),
		}, extra...)...)
	}
	broken := func(status string, cause error) jsvalue.Value {
		log.Printf("System Stats restart state read failed for %s: %v", statsRestartPath, cause)
		detail := utf16.Encode([]rune(cause.Error()))
		return state(jsvalue.Nil(), jsvalue.Str(statsRestartReason),
			jsvalue.Property("status", jsvalue.Str(status)),
			jsvalue.Property("error", jsvalue.Value{Kind: jsvalue.String, Text: detail[:min(len(detail), 160)]}))
	}
	raw, err := statsRead(statsRestartPath)
	if err != nil {
		return broken("unreadable", err)
	}
	parsed, err := jsvalue.Parse([]byte(raw))
	if err != nil {
		return broken("malformed", err)
	}
	if parsed.Kind != jsvalue.Object {
		return broken("malformed", errors.New("restart state must be a JSON object"))
	}
	reason := parsed.Get("reason")
	if reason.Kind != jsvalue.Undefined && reason.Kind != jsvalue.Null && reason.Kind != jsvalue.String {
		return broken("malformed", errors.New("reason must be a string or null"))
	}
	if !reason.Truthy() {
		reason = jsvalue.Str(statsRestartReason)
	}
	at := parsed.Get("restartAt")
	if at.Kind == jsvalue.Null {
		return state(at, reason, jsvalue.Property("status", jsvalue.Str("blocked")))
	}
	if at.Kind != jsvalue.String || !at.TrimmedString().Truthy() {
		return broken("malformed", errors.New("restartAt must be a non-empty string or null"))
	}
	return state(at, reason)
}

// Preserve startupHealth's public fields without exposing database paths or
// claiming a successful check from the connection pragmas alone. Without a
// started check the state is pending, or not_checked once the database is open.
func (b *backend) statsDatabase() jsvalue.Value {
	status, detail, health := "pending", jsvalue.Nil(), jsvalue.Nil()
	checkMS, timeoutMS, retryMS := jsvalue.Nil(), jsvalue.Nil(), jsvalue.Nil()
	attempts := 0
	switch {
	case b.db != nil && b.db.startup != nil:
		result := b.db.startup.snapshot()
		status, attempts = result.status, result.attempts
		timeoutMS = jsvalue.Num(float64(b.db.startup.timeout.Milliseconds()))
		if result.detail != "" {
			detail = jsvalue.Str(result.detail)
		}
		if result.finished {
			checkMS = jsvalue.Num(jsnum.Round(result.checkTime.Seconds() * 1000))
		}
		if result.retryIn > 0 {
			retryMS = jsvalue.Num(float64(result.retryIn.Milliseconds()))
		}
		switch status {
		case "damaged", "missing_core_tables", "missing", "unreadable", "checking":
			health = jsvalue.Str("database_" + status)
		case "not_checked", "not_checked_timeout":
			health = jsvalue.Str("database_not_checked")
		}
	case b.db != nil && b.db.syncStartupHealth.InitializedAt != "":
		status, health = "not_checked", jsvalue.Str("database_not_checked")
	}
	return jsvalue.Obj(
		jsvalue.Property("status", jsvalue.Str(status)),
		jsvalue.Property("detail", detail),
		jsvalue.Property("check", jsvalue.Str("quick_check")),
		jsvalue.Property("check_ms", checkMS),
		jsvalue.Property("timeout_ms", timeoutMS),
		jsvalue.Property("driver_mode", jsvalue.Nil()),
		jsvalue.Property("driver_error", jsvalue.Nil()),
		jsvalue.Property("native_addons", jsvalue.Nil()),
		jsvalue.Property("module_conflict", jsvalue.Bool(false)),
		jsvalue.Property("module_paths", jsvalue.Nil()),
		jsvalue.Property("attempts", jsvalue.Num(float64(attempts))),
		jsvalue.Property("retry_in_ms", retryMS),
		jsvalue.Property("health_state", health))
}
