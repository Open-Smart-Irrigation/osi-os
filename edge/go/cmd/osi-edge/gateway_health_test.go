package main

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	healthEUI      = "0016C001F1000001"
	healthOtherEUI = "0016C001F1000002"

	healthSampleRows = `SELECT json_array(gateway_device_eui, cpu_temp_c, mem_percent, load_1, load_5, load_15, fan_value, throttled)
		FROM gateway_health_samples ORDER BY id`
)

type healthRig struct {
	t      *testing.T
	b      *backend
	root   string
	writes []string
	// onWrite runs before each fan write.
	onWrite func()
}

// newHealthRig samples a synthetic image root into a disposable seed copy: no
// host proc or sysfs is read or written.
func newHealthRig(t *testing.T) *healthRig {
	t.Helper()
	root := t.TempDir()
	t.Setenv("OSI_EDGE_DATA_ROOT", root)
	t.Setenv("DEVICE_EUI", healthEUI)
	t.Setenv("OSI_HEALTH_RAW_RETENTION_DAYS", "")
	t.Setenv("OSI_HEALTH_HOURLY_RETENTION_DAYS", "")
	db, err := openDB(copySeed(t, t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	rig := &healthRig{t: t, b: &backend{db: db, healthSampling: true}, root: root}
	rig.b.fan.sysfs = runtimeFanRoot(false)
	if rig.b.fan.sysfs != filepath.Join(root, "sys") {
		t.Fatalf("fan root %q is outside the fixture", rig.b.fan.sysfs)
	}
	rig.b.fan.write = func(path, value string) error {
		relative, err := filepath.Rel(rig.b.fan.sysfs, path)
		if err != nil || strings.HasPrefix(relative, "..") {
			t.Fatalf("write outside the synthetic sysfs: %s", path)
		}
		if rig.onWrite != nil {
			rig.onWrite()
		}
		rig.writes = append(rig.writes, filepath.ToSlash(relative)+"="+value)
		return os.WriteFile(path, []byte(value), 0o600)
	}
	rig.exec("DELETE FROM gateway_health_samples")
	rig.exec("DELETE FROM gateway_health_hourly")
	return rig
}

func (rig *healthRig) set(path, content string) {
	rig.t.Helper()
	writeFixture(rig.t, filepath.Join(rig.root, path), []byte(content+"\n"))
}

// board is a Pi 5 with every reading available and the fan under kernel control.
func (rig *healthRig) board() {
	rig.t.Helper()
	for path, content := range map[string]string{
		"proc/loadavg": "0.125 1.005 2.5 1/234 5678",
		"proc/meminfo": "MemTotal:        4194304 kB\nMemFree:             100 kB\nMemAvailable:    1048576 kB",
		"sys/devices/platform/soc/soc:firmware/get_throttled": "0x50005",
		"sys/" + fanHwmon + "name":                            "pwmfan",
		"sys/" + fanHwmon + "pwm1":                            "75",
		"sys/" + fanHwmon + "pwm1_enable":                     "1",
		"sys/" + fanZoneDir + "mode":                          "enabled",
		"sys/" + fanZoneDir + "policy":                        "step_wise",
		"sys/" + fanZoneDir + "available_policies":            "step_wise user_space ",
		"sys/" + fanZoneDir + "temp":                          "48234",
		"sys/" + fanZoneDir + "cdev0/type":                    "pwm-fan",
	} {
		rig.set(path, content)
	}
}

// hotManual is a manual fan speed above the thermal limit.
func (rig *healthRig) hotManual() {
	rig.t.Helper()
	rig.board()
	rig.set("sys/"+fanZoneDir+"policy", "user_space")
	rig.set("sys/"+fanZoneDir+"temp", "90000")
}

func (rig *healthRig) exec(statement string, args ...any) {
	rig.t.Helper()
	if _, err := rig.b.db.ExecContext(context.Background(), statement, args...); err != nil {
		rig.t.Fatal(err)
	}
}

// rows is a one-column text query.
func (rig *healthRig) rows(query string) []string {
	rig.t.Helper()
	found, err := rig.b.db.QueryContext(context.Background(), query)
	if err != nil {
		rig.t.Fatal(err)
	}
	defer found.Close()
	var out []string
	for found.Next() {
		var row string
		if err := found.Scan(&row); err != nil {
			rig.t.Fatal(err)
		}
		out = append(out, row)
	}
	if err := found.Err(); err != nil {
		rig.t.Fatal(err)
	}
	return out
}

func (rig *healthRig) expect(query string, want ...string) {
	rig.t.Helper()
	if got := rig.rows(query); !slices.Equal(got, want) {
		rig.t.Errorf("%s\n got %q\nwant %q", query, got, want)
	}
}

func (rig *healthRig) tick(name string) {
	rig.t.Helper()
	if err := rig.b.tick(rig.t.Context(), name); err != nil {
		rig.t.Fatal(err)
	}
}

func TestGatewayHealthSampleStoresTheReadings(t *testing.T) {
	rig := newHealthRig(t)
	rig.board()
	before := time.Now().UTC().Truncate(time.Millisecond)
	rig.tick("fan-thermal-safety")
	after := time.Now().UTC()

	rig.expect(healthSampleRows, `["`+healthEUI+`",48.2,75.0,0.13,1.0,2.5,75.0,327685]`)
	stored := rig.rows("SELECT sampled_at FROM gateway_health_samples")
	if len(stored) != 1 {
		t.Fatalf("sampled_at rows = %q", stored)
	}
	at, err := time.Parse("2006-01-02T15:04:05.000Z", stored[0])
	if err != nil || at.Before(before) || at.After(after) {
		t.Errorf("sampled_at = %q between %s and %s: %v", stored[0], before, after, err)
	}
	if len(rig.writes) != 0 {
		t.Errorf("sampling wrote the fan: %q", rig.writes)
	}
}

func TestGatewayHealthSampleWithoutReadingsStoresNulls(t *testing.T) {
	rig := newHealthRig(t)
	t.Setenv("DEVICE_EUI", "")
	rig.tick("fan-thermal-safety")
	rig.expect(healthSampleRows, `["UNKNOWN",null,null,null,null,null,null,null]`)

	// An unreadable value is NULL; the other readings are kept.
	rig.exec("DELETE FROM gateway_health_samples")
	t.Setenv("DEVICE_EUI", healthEUI)
	rig.board()
	rig.set("sys/"+fanZoneDir+"temp", "hot")
	rig.set("sys/"+fanHwmon+"pwm1", "off")
	rig.set("sys/devices/platform/soc/soc:firmware/get_throttled", "none")
	rig.tick("fan-thermal-safety")
	rig.expect(healthSampleRows, `["`+healthEUI+`",null,75.0,0.13,1.0,2.5,null,null]`)
	if len(rig.writes) != 0 {
		t.Errorf("sampling wrote the fan: %q", rig.writes)
	}
}

func TestGatewayHealthZeroBackendDoesNotSample(t *testing.T) {
	rig := newHealthRig(t)
	rig.board()
	rig.b.healthSampling = false
	rig.tick("fan-thermal-safety")
	rig.expect(healthSampleRows)
}

func TestGatewayHealthThermalSafetyRunsFirst(t *testing.T) {
	rig := newHealthRig(t)
	rig.hotManual()
	rig.onWrite = func() { rig.expect(healthSampleRows) }
	rig.tick("fan-thermal-safety")
	if want := []string{fanPWM + "255", fanPolicyKernel}; !slices.Equal(rig.writes, want) {
		t.Errorf("writes = %q, want %q", rig.writes, want)
	}
	// The sample sees the fan after the hand-back.
	rig.expect(healthSampleRows, `["`+healthEUI+`",90.0,75.0,0.13,1.0,2.5,255.0,327685]`)
}

func TestGatewayHealthThermalSafetyWithoutADatabase(t *testing.T) {
	for _, failure := range []string{"no database", "closed database"} {
		t.Run(failure, func(t *testing.T) {
			rig := newHealthRig(t)
			rig.hotManual()
			if failure == "no database" {
				rig.b.db = nil
			} else if err := rig.b.db.Close(); err != nil {
				t.Fatal(err)
			}
			rig.tick("fan-thermal-safety")
			if want := []string{fanPWM + "255", fanPolicyKernel}; !slices.Equal(rig.writes, want) {
				t.Errorf("writes = %q, want %q", rig.writes, want)
			}
			if logged := rig.b.healthError != ""; logged != (failure == "closed database") {
				t.Errorf("healthError = %q", rig.b.healthError)
			}
		})
	}
}

func TestGatewayHealthRollupAggregatesClosedHoursPerGateway(t *testing.T) {
	rig := newHealthRig(t)
	sample := func(eui, at string, values ...any) {
		t.Helper()
		rig.exec(healthInsertSQL, append([]any{eui, at}, values...)...)
	}
	sample(healthEUI, "2026-06-28T09:00:12.000Z", 60.0, 30.0, 1.0, 1.0, 1.0, 100.0, 0)
	sample(healthEUI, "2026-06-28T09:01:12.000Z", 70.0, 40.0, 2.0, 2.0, 2.0, 200.0, 262148)
	sample(healthEUI, "2026-06-28T09:02:12.000Z", 80.0, 50.0, 3.0, 3.0, 3.0, nil, 262144)
	sample(healthEUI, "2026-06-28T10:00:12.000Z", nil, nil, nil, nil, nil, nil, nil)
	sample(healthOtherEUI, "2026-06-28T09:00:30.000Z", 20.0, 10.0, 0.5, 0.5, 0.5, 0.0, 0)
	// An hour that has not closed.
	sample(healthEUI, time.Now().UTC().Add(2*time.Hour).Format("2006-01-02T15:04:05.000Z"), 50.0, 30.0, 0.1, 0.1, 0.1, nil, nil)

	now := time.Date(2026, 6, 30, 10, 30, 0, 0, time.UTC)
	for range 2 {
		if err := rig.b.gatewayHealthRollup(t.Context(), now); err != nil {
			t.Fatal(err)
		}
	}
	rig.expect(`SELECT json_array(gateway_device_eui, hour_start, sample_count,
		cpu_temp_c_min, cpu_temp_c_mean, cpu_temp_c_max, mem_percent_min, mem_percent_mean, mem_percent_max,
		load_1_min, load_1_mean, load_1_max, load_5_min, load_5_mean, load_5_max, load_15_min, load_15_mean, load_15_max,
		fan_value_min, fan_value_mean, fan_value_max, throttled_max)
		FROM gateway_health_hourly ORDER BY gateway_device_eui, hour_start`,
		`["`+healthEUI+`","2026-06-28T09:00:00Z",3,60.0,70.0,80.0,30.0,40.0,50.0,1.0,2.0,3.0,1.0,2.0,3.0,1.0,2.0,3.0,100.0,150.0,200.0,262148]`,
		`["`+healthEUI+`","2026-06-28T10:00:00Z",1,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null]`,
		`["`+healthOtherEUI+`","2026-06-28T09:00:00Z",1,20.0,20.0,20.0,10.0,10.0,10.0,0.5,0.5,0.5,0.5,0.5,0.5,0.5,0.5,0.5,0.0,0.0,0.0,0]`)
	rig.expect("SELECT CAST(COUNT(*) AS TEXT) FROM gateway_health_samples", "6")
}

func TestGatewayHealthRetentionPrunesAfterTheRollup(t *testing.T) {
	rig := newHealthRig(t)
	t.Setenv("OSI_HEALTH_RAW_RETENTION_DAYS", "2")
	t.Setenv("OSI_HEALTH_HOURLY_RETENTION_DAYS", "3")
	for _, at := range []string{
		"2026-06-20T00:00:00.000Z",
		"2026-06-28T09:59:59.999Z",
		"2026-06-28T10:00:00.000Z", // the raw cutoff, a whole hour
		"2026-06-28T10:15:00.000Z",
	} {
		rig.exec(healthInsertSQL, healthEUI, at, 40.0, 30.0, 1.0, 1.0, 1.0, nil, nil)
	}
	for _, hour := range []string{"2026-06-27T10:00:00Z", "2026-06-27T11:00:00Z"} {
		rig.exec("INSERT INTO gateway_health_hourly (gateway_device_eui, hour_start, sample_count) VALUES (?,?,1)", healthEUI, hour)
	}
	// Raw cutoff 2026-06-28T10:00, hourly cutoff 2026-06-27T10:30.
	if err := rig.b.gatewayHealthRollup(t.Context(), time.Date(2026, 6, 30, 10, 30, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	rig.expect("SELECT sampled_at FROM gateway_health_samples ORDER BY sampled_at",
		"2026-06-28T10:00:00.000Z", "2026-06-28T10:15:00.000Z")
	// The pruned 09:59 sample was rolled up first.
	rig.expect("SELECT hour_start FROM gateway_health_hourly ORDER BY hour_start",
		"2026-06-27T11:00:00Z", "2026-06-28T09:00:00Z", "2026-06-28T10:00:00Z")
}

func TestGatewayHealthRetentionOutsideTheDateRangeChangesNothing(t *testing.T) {
	rig := newHealthRig(t)
	t.Setenv("OSI_HEALTH_RAW_RETENTION_DAYS", "999999999999")
	rig.exec(healthInsertSQL, healthEUI, "2026-06-20T00:00:00.000Z", 40.0, 30.0, 1.0, 1.0, 1.0, nil, nil)
	if err := rig.b.gatewayHealthRollup(t.Context(), time.Date(2026, 6, 30, 0, 0, 0, 0, time.UTC)); err == nil {
		t.Fatal("want an invalid time value")
	}
	rig.expect("SELECT CAST(COUNT(*) AS TEXT) FROM gateway_health_samples", "1")
	rig.expect("SELECT hour_start FROM gateway_health_hourly")
}

func TestGatewayHealthParsing(t *testing.T) {
	for _, c := range []struct {
		override string
		want     float64
	}{
		{"", 14}, {" 7days", 7}, {"2.9", 2}, {"0", 14}, {"-3", 14}, {"abc", 14},
	} {
		if got := healthRetentionDays(c.override, 14); got != c.want {
			t.Errorf("healthRetentionDays(%q) = %v, want %v", c.override, got, c.want)
		}
	}
	for _, c := range []struct {
		text string
		want int64
		ok   bool
	}{
		{"0x50005", 0x50005, true}, {"0X40000", 0x40000, true}, {"50000", 0x50000, true},
		{"0", 0, true}, {"0x", 0, false}, {"none", 0, false},
	} {
		if got, ok := healthThrottled(c.text); ok != c.ok || ok && got != c.want {
			t.Errorf("healthThrottled(%q) = %d, %t", c.text, got, ok)
		}
	}
}

func TestGatewayHealthRunsOnTheExistingSchedules(t *testing.T) {
	timer := timers[healthRollupCron]
	if timer == nil || timer.next == nil {
		t.Fatalf("rollup timer = %+v", timer)
	}
	withProcessZone(t, time.UTC) // not the host's zone
	next := timer.next(time.Date(2026, 6, 30, 12, 0, 0, 0, time.UTC)).In(time.UTC)
	if next.Hour() != 2 || next.Minute() != 10 {
		t.Errorf("next rollup = %s, want 02:10", next)
	}
	i := slices.IndexFunc(nodeRedCrons, func(c nodeRedCron) bool { return c.name == healthRollupCron })
	if i < 0 || nodeRedCrons[i].hour != 2 || nodeRedCrons[i].minute != 10 || !nodeRedCrons[i].crontab {
		t.Errorf("the rollup is not the 02:10 crontab cron: %+v", nodeRedCrons)
	}

	rig := newHealthRig(t)
	rig.exec(healthInsertSQL, healthEUI, time.Now().UTC().Add(-3*time.Hour).Format("2006-01-02T15:04:05.000Z"),
		40.0, 30.0, 1.0, 1.0, 1.0, nil, nil)
	rig.tick(healthRollupCron)
	rig.expect("SELECT CAST(COUNT(*) AS TEXT) FROM gateway_health_hourly", "1")
}

// Hold the farm connection past a short parent deadline. The fan must still
// return to kernel control, and the next tick must be free to sample.
func TestGatewayHealthBusyDatabase(t *testing.T) {
	rig := newHealthRig(t)
	rig.hotManual()
	rows, err := rig.b.db.QueryContext(t.Context(), "SELECT 1")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	err = rig.b.tick(ctx, "fan-thermal-safety")
	if closeErr := rows.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	if err != nil || rig.b.healthError != context.DeadlineExceeded.Error() {
		t.Fatalf("tick = %v, sample error = %q", err, rig.b.healthError)
	}
	if !slices.Equal(rig.writes, []string{fanPWM + "255", fanPolicyKernel}) {
		t.Fatalf("hand-back = %q", rig.writes)
	}
	rig.expect(healthSampleRows)
	rig.tick("fan-thermal-safety")
	rig.expect("SELECT CAST(COUNT(*) AS TEXT) FROM gateway_health_samples", "1")
	if rig.b.healthError != "" {
		t.Fatalf("next sample: %s", rig.b.healthError)
	}
}

func TestGatewayHealthThrottledPaths(t *testing.T) {
	const (
		pi4Path = "sys/devices/platform/soc/soc:firmware/get_throttled"
		pi5Path = "sys/devices/platform/soc@107c000000/soc@107c000000:firmware/get_throttled"
	)
	cases := []struct {
		name  string
		files map[string]string
		want  string
	}{
		{
			name:  "pi4_path",
			files: map[string]string{pi4Path: "0x50005"},
			want:  `["` + healthEUI + `",null,null,null,null,null,null,327685]`,
		},
		{
			name:  "pi5_kernel_612_path",
			files: map[string]string{pi5Path: "0x50005"},
			want:  `["` + healthEUI + `",null,null,null,null,null,null,327685]`,
		},
		{
			name:  "pi4_wins_over_pi5",
			files: map[string]string{pi4Path: "0x1", pi5Path: "0x2"},
			want:  `["` + healthEUI + `",null,null,null,null,null,null,1]`,
		},
		{
			name:  "neither_present",
			files: nil,
			want:  `["` + healthEUI + `",null,null,null,null,null,null,null]`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rig := newHealthRig(t)
			for path, content := range tc.files {
				rig.set(path, content)
			}
			rig.tick("fan-thermal-safety")
			rig.expect(healthSampleRows, tc.want)
		})
	}
}
