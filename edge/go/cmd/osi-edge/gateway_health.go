package main

// Gateway health persistence and retention: gateway-health-persist-fn and
// gateway-health-rollup-fn at 86d3e16c. The tables come from migration 0002;
// nothing here creates or alters them.
//
// Differences from the flow:
//   - A sample write is bounded, so a stuck database cannot hold back the next
//     thermal safety call, which shares the sample's timer.
//   - Node status texts are log lines. A failed sample write, a missing table
//     included, is logged once until the text changes or a write succeeds.
//   - The rollup's row totals, shown only in its status, are not read.

import (
	"context"
	"errors"
	"io/fs"
	"log"
	"math"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsnum"
	"osi-edge/internal/jsvalue"
)

const (
	// healthRollupCron is the inject node's id.
	healthRollupCron   = "gateway-health-rollup-tick"
	healthWriteTimeout = 10 * time.Second
)

// Pi 4 uses soc:firmware; Pi 5 on kernel 6.12 uses soc@107c000000:firmware.
var healthThrottledPaths = []string{
	"/sys/devices/platform/soc/soc:firmware/get_throttled",
	"/sys/devices/platform/soc@107c000000/soc@107c000000:firmware/get_throttled",
}

const healthInsertSQL = "INSERT INTO gateway_health_samples (gateway_device_eui, sampled_at, cpu_temp_c, mem_percent, load_1, load_5, load_15, fan_value, throttled) VALUES (?,?,?,?,?,?,?,?,?)"

// healthRollupSQL aggregates every closed hour still in the raw table, so a
// missed night is made up while its samples are retained.
const healthRollupSQL = "INSERT OR REPLACE INTO gateway_health_hourly (gateway_device_eui, hour_start, sample_count, cpu_temp_c_min, cpu_temp_c_mean, cpu_temp_c_max, mem_percent_min, mem_percent_mean, mem_percent_max, load_1_min, load_1_mean, load_1_max, load_5_min, load_5_mean, load_5_max, load_15_min, load_15_mean, load_15_max, fan_value_min, fan_value_mean, fan_value_max, throttled_max, computed_at) SELECT gateway_device_eui, strftime('%Y-%m-%dT%H:00:00Z', sampled_at), COUNT(*), MIN(cpu_temp_c), AVG(cpu_temp_c), MAX(cpu_temp_c), MIN(mem_percent), AVG(mem_percent), MAX(mem_percent), MIN(load_1), AVG(load_1), MAX(load_1), MIN(load_5), AVG(load_5), MAX(load_5), MIN(load_15), AVG(load_15), MAX(load_15), MIN(fan_value), AVG(fan_value), MAX(fan_value), MAX(throttled), strftime('%Y-%m-%dT%H:%M:%fZ','now') FROM gateway_health_samples WHERE sampled_at < strftime('%Y-%m-%dT%H:00:00.000Z','now') GROUP BY gateway_device_eui, strftime('%Y-%m-%dT%H:00:00Z', sampled_at)"

// healthHexDigits is what parseInt(text, 16) reads.
var healthHexDigits = regexp.MustCompile(`^[+-]?[0-9A-Fa-f]+`)

func init() {
	registerCalendarTimer(healthRollupCron, func(after time.Time) time.Time {
		return cronosDailyNext(after, dailyScheduleLocation(), 2, 10)
	}, (*backend).gatewayHealthRollupTick)
}

// gatewayHealthSampleTick is Gateway Health Sample Tick. Thermal safety runs
// first and needs no database; its error is the tick's.
func (b *backend) gatewayHealthSampleTick(ctx context.Context) error {
	safety := b.fanSafetyTick(ctx)
	if b.healthSampling && b.db != nil {
		b.persistGatewayHealth(ctx)
	}
	return safety
}

// persistGatewayHealth stores one sample. A reading that cannot be taken is
// NULL. It reads the fan and never writes to it.
func (b *backend) persistGatewayHealth(ctx context.Context) {
	eui := os.Getenv("DEVICE_EUI")
	if eui == "" {
		eui = "UNKNOWN"
	}
	var temperature, memory, load1, load5, load15, fan, throttled any

	if text, ok := healthSysfs("temp", statsTemperaturePath); ok {
		if milli := statsParseInt(text); !math.IsNaN(milli) {
			temperature = jsnum.Round(milli/100) / 10
		}
	}
	if total, free, err := statsMemory(); err != nil {
		log.Printf("Gateway health memory: %v", err)
	} else {
		memory = jsnum.Round((total - free) / total * 100)
	}
	if load, err := statsLoad(); err != nil {
		log.Printf("Gateway health load: %v", err)
	} else {
		hundredths := func(n float64) float64 { return jsnum.Round(n*100) / 100 }
		load1, load5, load15 = hundredths(load[0]), hundredths(load[1]), hundredths(load[2])
	}
	if available, reading := b.fan.stats(); available && reading.value.Kind == jsvalue.Number {
		fan = reading.value.Num
	}
	if bits, ok := healthReadThrottled(); ok {
		throttled = bits
	}
	sampledAt := jsdate.ISOString(eventTraceNow())

	writeCtx, cancel := context.WithTimeout(ctx, healthWriteTimeout)
	defer cancel()
	if _, err := b.db.ExecContext(writeCtx, healthInsertSQL, eui, sampledAt, temperature, memory,
		load1, load5, load15, fan, throttled); err != nil {
		if text := err.Error(); text != b.healthError {
			b.healthError = text
			log.Printf("Persist Gateway Health failed: %s", text)
		}
		return
	}
	b.healthError = ""
}

// healthSysfs reads a sysfs node the board may not have: absence is silent.
func healthSysfs(what, path string) (string, bool) {
	data, err := os.ReadFile(imagePath(path))
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			log.Printf("Gateway health %s: %v", what, err)
		}
		return "", false
	}
	return jsvalue.Trim(string(data)), true
}

// healthReadThrottled tries the Pi 4 firmware path first, then the Pi 5
// kernel 6.12 path. Absence of both is silent and stores NULL.
func healthReadThrottled() (int64, bool) {
	for _, path := range healthThrottledPaths {
		if text, ok := healthSysfs("throttle", path); ok {
			return healthThrottled(text)
		}
	}
	return 0, false
}

// healthThrottled is the firmware's hexadecimal throttle bitfield.
func healthThrottled(text string) (int64, bool) {
	if strings.HasPrefix(text, "0x") || strings.HasPrefix(text, "0X") {
		text = text[2:]
	}
	bits, err := strconv.ParseInt(healthHexDigits.FindString(text), 16, 64)
	return bits, err == nil
}

// healthRetentionDays is parseInt of the trimmed override; fallback without a
// finite number of at least one day.
func healthRetentionDays(override string, fallback float64) float64 {
	days := statsParseInt(override)
	if math.IsNaN(days) || math.IsInf(days, 0) || days < 1 {
		return fallback
	}
	return days
}

func (b *backend) gatewayHealthRollupTick(ctx context.Context) error {
	if b.db == nil {
		return nil
	}
	if err := b.gatewayHealthRollup(ctx, eventTraceNow()); err != nil {
		log.Printf("Gateway Health Rollup failed: %v", err)
	}
	return nil
}

// gatewayHealthRollup rolls up the closed hours, then prunes raw samples and
// then hourly rows, each statement on its own as in the flow. now sets the
// retention cutoffs only; which hours are closed is SQLite's clock. The raw
// cutoff is a whole hour, so no hour is ever rolled up from part of its rows.
func (b *backend) gatewayHealthRollup(ctx context.Context, now time.Time) error {
	const dayMS, hourMS = 86400000, 3600000
	rawDays := healthRetentionDays(os.Getenv("OSI_HEALTH_RAW_RETENTION_DAYS"), 14)
	hourlyDays := healthRetentionDays(os.Getenv("OSI_HEALTH_HOURLY_RETENTION_DAYS"), 365)
	rawMS := math.Floor((float64(now.UnixMilli())-rawDays*dayMS)/hourMS) * hourMS
	hourlyMS := float64(now.UnixMilli()) - hourlyDays*dayMS
	// Outside the Date range toISOString throws before the first statement.
	if math.Abs(rawMS) > 8.64e15 || math.Abs(hourlyMS) > 8.64e15 {
		return errors.New("Invalid time value")
	}
	cutoff := func(ms float64) string { return jsdate.ISOString(time.UnixMilli(int64(ms))) }

	if _, err := b.db.ExecContext(ctx, healthRollupSQL); err != nil {
		return err
	}
	var pruned [2]int64
	for i, prune := range []struct{ statement, before string }{
		{"DELETE FROM gateway_health_samples WHERE sampled_at < ?", cutoff(rawMS)},
		{"DELETE FROM gateway_health_hourly WHERE hour_start < ?", cutoff(hourlyMS)},
	} {
		result, err := b.db.ExecContext(ctx, prune.statement, prune.before)
		if err != nil {
			return err
		}
		if pruned[i], err = result.RowsAffected(); err != nil {
			return err
		}
	}
	if pruned[0] == 0 && pruned[1] == 0 {
		return nil
	}
	if _, err := b.db.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		log.Printf("Gateway Health Rollup checkpoint: %v", err)
	}
	log.Printf("Gateway Health Rollup: pruned %d raw samples and %d hourly rows", pruned[0], pruned[1])
	return nil
}
