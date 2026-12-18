package main

// The ranges over 24 hours of a field on a history card: key resolution from
// resolveDeviceFieldRollupKey and the source-keyed reads of aggregateDeviceData,
// with retained rollups, recovery of the missing buckets and today's live rows.
// Only the requested device is read and nothing is written. The reference's
// bucket grid is computed per instant, so an empty bucket costs nothing.

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"math"
	"slices"
	"strings"
	"time"

	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsnum"
	"osi-edge/internal/jstimezone"
	"osi-edge/internal/jsvalue"
)

type sensorHistoryKey struct {
	zoneID                  float64
	timezone, card, channel string
}

// sensorHistoryCard is the history card whose channel list holds a permitted
// field's channel, or "" for a field that no card charts.
func sensorHistoryCard(channel string) string {
	switch channel {
	case "swt_1", "swt_2", "swt_3":
		return "soil"
	case "ambient_temperature", "relative_humidity", "ext_temperature_c", "light_lux",
		"rain_mm_per_hour", "rain_mm_per_10min", "rain_mm_today",
		"wind_speed_mps", "wind_gust_mps", "barometric_pressure_hpa", "uv_index":
		return "environment"
	case "dendro_stem_change_um", "dendro_position_mm", "dendro_position_raw_mm",
		"dendro_delta_mm", "dendro_ratio", "adc_ch0v", "adc_ch1v":
		return "dendro"
	}
	for _, prefix := range []string{"vwc_", "soil_vic_", "soil_temp_", "soil_ec_"} {
		if strings.HasPrefix(channel, prefix) {
			return "soil"
		}
	}
	return ""
}

// sensorHistorySource is isSoilSource, isEnvironmentSource or isDendroSource,
// with channelsForCard's SWT3 rule for an LSN50.
func sensorHistorySource(device analysisChannelsRow, card, channel string) bool {
	flag := func(name string) bool { return device.flag(name, name) }
	kind := upperTrim(device.either("type_id").orString(""))
	lsn50 := kind == "DRAGINO_LSN50"
	chameleon := flag("chameleon_enabled")
	dendro, rain, flow := flag("dendro_enabled"), flag("rain_gauge_enabled"), flag("flow_meter_enabled")
	switch card {
	case "soil":
		if lsn50 {
			if chameleon {
				return true
			}
			return channel != "swt_3" && !dendro && !rain && !flow &&
				(flag("watermark_evidence") || !flag("temp_enabled"))
		}
		return chameleon || kind == "KIWI_SENSOR" || kind == "TEKTELIC_CLOVER" || kind == "DRAGINO_SDI12"
	case "environment":
		if lsn50 {
			// A WATERMARK node's temperature is a soil temperature.
			soilTemperature := flag("watermark_evidence") && !dendro && !rain && !flow &&
				(!chameleon || flag("watermark_calibration_retained"))
			return !soilTemperature && flag("temp_enabled")
		}
		return kind == "KIWI_SENSOR" || kind == "TEKTELIC_CLOVER" || kind == "SENSECAP_S2120" || kind == "AQUASCOPE_LORAIN"
	case "dendro":
		return lsn50 && dendro
	}
	return false
}

// sensorHistoryKey resolves the card of one device's field. found is false
// where the reference falls back to raw rows: no card for the field, a device
// that is deleted, not the owner's or not a source of the card, or no live zone.
func (b *backend) sensorHistoryKey(ctx context.Context, eui, field string, owner []any) (key sensorHistoryKey, found bool, err error) {
	channel := field
	switch field {
	case "swt_wm1":
		channel = "swt_1"
	case "swt_wm2":
		channel = "swt_2"
	}
	card := sensorHistoryCard(channel)
	if card == "" {
		return key, false, nil
	}
	devices, err := analysisChannelsDevices(ctx, b.db, " AND d.deveui = ?"+rainOwnerSQL("d", owner),
		append([]any{eui}, owner...)...)
	if err != nil || len(devices) == 0 || !sensorHistorySource(devices[0], card, channel) {
		return key, false, err
	}
	zone := devices[0]["irrigation_zone_id"]
	var uuid, timezone storedValue
	err = b.db.QueryRowContext(ctx, "SELECT zone_uuid, timezone FROM irrigation_zones WHERE id = ? AND deleted_at IS NULL",
		zone.arg()).Scan(&uuid, &timezone)
	if errors.Is(err, sql.ErrNoRows) {
		return key, false, nil
	}
	if err != nil || jsvalue.Trim(uuid.orString("")) == "" {
		return key, false, err
	}
	return sensorHistoryKey{zone.number(), jsvalue.Trim(timezone.orString("")), card, channel}, true, nil
}

// sensorGrid is aggregationBuckets over [start, end) in Unix milliseconds:
// steps from start, or with loc the zone's calendar days, the first and last
// clipped to the range.
type sensorGrid struct {
	start, end, step int64
	loc              *time.Location
	days             map[time.Time]int64
}

func (g sensorGrid) dayStart(date time.Time) int64 {
	at, ok := g.days[date]
	if !ok {
		at = zoneEnvDayStart(date, g.loc).UnixMilli()
		g.days[date] = at
	}
	return at
}

// bucket is the bucket holding an instant at or after start.
func (g sensorGrid) bucket(at int64) (from, to int64) {
	if g.loc == nil {
		from = g.start + (at-g.start)/g.step*g.step
		return from, min(g.end, from+g.step)
	}
	year, month, day := time.UnixMilli(at).In(g.loc).Date()
	date := time.Date(year, month, day, 0, 0, 0, 0, time.UTC)
	next := g.dayStart(date.AddDate(0, 0, 1))
	// An hour repeated by a fall-back at midnight belongs to the later date.
	if at >= next {
		date = date.AddDate(0, 0, 1)
		next = g.dayStart(date.AddDate(0, 0, 1))
	}
	return max(g.start, g.dayStart(date)), min(g.end, next)
}

type sensorSample struct {
	at      int64
	id      float64
	value   float64
	present bool
}

// sensorHistoryNumber is toFiniteNumber: null and an empty string are missing,
// not zero.
func sensorHistoryNumber(value jsvalue.Value) (float64, bool) {
	if value.Kind == jsvalue.Null || value.Kind == jsvalue.Undefined ||
		(value.Kind == jsvalue.String && len(value.Text) == 0) {
		return 0, false
	}
	number := value.MustNumber()
	return number, !math.IsNaN(number) && !math.IsInf(number, 0)
}

// sensorHistoryInstant is Date.parse of a stored value.
func sensorHistoryInstant(value jsvalue.Value) (int64, bool) {
	if value.Kind == jsvalue.Null {
		return 0, false
	}
	at, ok := jsdate.Parse(value.MustString(), dailyScheduleLocation())
	return at.UnixMilli(), ok
}

// sensorSamples reads one device's channel in [start, end), in recorded_at text
// and id order. SWT1 and SWT2 fall back to their WATERMARK columns. channel
// must come from sensorHistoryKey. read counts the rows the query returned.
func (b *backend) sensorSamples(ctx context.Context, eui, channel string, start, end int64, limit int) (samples []sensorSample, read int, err error) {
	fields := []string{channel}
	switch channel {
	case "swt_1":
		fields = append(fields, "swt_wm1")
	case "swt_2":
		fields = append(fields, "swt_wm2")
	}
	within, bounds := rainRangeSQL("recorded_at", time.UnixMilli(start).UTC(), time.UnixMilli(end).UTC(), false)
	args := append([]any{eui}, bounds...)
	rows, err := queryValues(ctx, b.db, "SELECT id, recorded_at, "+strings.Join(fields, ", ")+
		" FROM device_data WHERE deveui = ? AND "+within+" ORDER BY recorded_at ASC, id ASC LIMIT ?",
		append(args, limit+1)...)
	if err != nil {
		return nil, 0, err
	}
	if len(rows) > limit {
		return nil, 0, errSensorHistoryLimit
	}
	for _, row := range rows {
		parsed, ok := parseRecordedAtMs(row.Get("recorded_at"))
		at := parsed.UnixMilli()
		if !ok || at < start || at >= end {
			continue
		}
		sample := sensorSample{at: at, id: row.Get("id").MustNumber()}
		for _, field := range fields {
			if sample.value, sample.present = sensorHistoryNumber(row.Get(field)); sample.present {
				break
			}
		}
		samples = append(samples, sample)
	}
	return samples, len(rows), nil
}

// sensorLatestPerInstant is sourcePartitions' duplicate rule: the highest id
// wins an instant, even without a value. The result is in time order.
func sensorLatestPerInstant(samples []sensorSample) []sensorSample {
	slices.SortStableFunc(samples, func(a, b sensorSample) int {
		return cmp.Or(cmp.Compare(a.at, b.at), cmp.Compare(a.id, b.id))
	})
	latest := samples[:0]
	for i, sample := range samples {
		if i+1 == len(samples) || samples[i+1].at != sample.at {
			latest = append(latest, sample)
		}
	}
	return latest
}

type sensorPoint struct {
	t     string
	value float64
}

// sensorBucketPoints is each bucket's latest value, except in the retained
// buckets. samples are in time order. SWT keeps full precision.
func sensorBucketPoints(samples []sensorSample, grid sensorGrid, retained map[int64]jsvalue.Value, channel string) []sensorPoint {
	latest := map[int64]float64{}
	var buckets []int64
	for _, sample := range samples {
		if !sample.present {
			continue
		}
		from, _ := grid.bucket(sample.at)
		if _, stored := retained[from]; stored {
			continue
		}
		if _, seen := latest[from]; !seen {
			buckets = append(buckets, from)
		}
		latest[from] = sample.value
	}
	var points []sensorPoint
	for _, from := range buckets {
		value := latest[from]
		if !strings.HasPrefix(channel, "swt_") {
			value = jsnum.Round(value*1000) / 1000
		}
		if !math.IsInf(value, 0) {
			points = append(points, sensorPoint{jsdate.ISOString(time.UnixMilli(from)), value})
		}
	}
	return points
}

// sensorRollupSamples is Number(row.sample_count || 0).
func sensorRollupSamples(row jsvalue.Value) float64 {
	count, _ := sensorHistoryNumber(row.Get("sample_count"))
	return count
}

// betterSensorRollup is betterRetainedRollup: samples, then coverage, then the
// later write, then the higher id.
func betterSensorRollup(candidate, current jsvalue.Value) bool {
	if has := sensorRollupSamples(candidate) > 0; has != (sensorRollupSamples(current) > 0) {
		return has
	}
	coverage, hasCoverage := sensorHistoryNumber(candidate.Get("coverage_pct"))
	other, hasOther := sensorHistoryNumber(current.Get("coverage_pct"))
	if hasCoverage != hasOther || (hasCoverage && coverage != other) {
		return !hasOther || (hasCoverage && coverage > other)
	}
	written, hasWritten := sensorHistoryInstant(candidate.Get("computed_at"))
	before, hasBefore := sensorHistoryInstant(current.Get("computed_at"))
	if hasWritten != hasBefore || (hasWritten && written != before) {
		return !hasBefore || (hasWritten && written > before)
	}
	return candidate.Get("id").MustNumber() > current.Get("id").MustNumber()
}

// retainedSensorRollups keeps one stored row of the device's own source key per
// grid bucket. Pooled card rows and other devices' rows are never read.
func (b *backend) retainedSensorRollups(ctx context.Context, eui string, key sensorHistoryKey, level string, grid sensorGrid) (map[int64]jsvalue.Value, error) {
	rows, err := queryValues(ctx, b.db, `SELECT id, bucket_start, latest_value, mean_value, coverage_pct, sample_count, computed_at
		FROM history_channel_rollups
		WHERE zone_id = ? AND card_type = ? AND logical_source_key = ? AND bucket_level = ?
		AND bucket_start >= ? AND bucket_start < ? AND channel_id = ?
		ORDER BY bucket_start ASC`,
		key.zoneID, key.card, key.card+"-src-"+analysisChannelsHash(eui, 12), level,
		jsdate.ISOString(time.UnixMilli(grid.start)), jsdate.ISOString(time.UnixMilli(grid.end)), key.channel)
	if err != nil {
		return nil, err
	}
	retained := map[int64]jsvalue.Value{}
	for _, row := range rows {
		at, ok := sensorHistoryInstant(row.Get("bucket_start"))
		if !ok || at < grid.start || at >= grid.end {
			continue
		}
		from, _ := grid.bucket(at)
		if current, stored := retained[from]; !stored || betterSensorRollup(row, current) {
			retained[from] = row
		}
	}
	return retained, nil
}

// longSensorHistory lists the latest value per bucket in [start, end): 15
// minutes up to 48 hours, then hourly up to 8 days, daily up to 120 days and
// weekly. From hourly on, stored rollups answer the days before the zone's
// today, raw rows the buckets they miss and today. Both raw reads share one
// row limit. A point's instant is its bucket's start.
func (b *backend) longSensorHistory(ctx context.Context, eui string, key sensorHistoryKey, hours float64, start, end time.Time) (jsvalue.Value, error) {
	from, to := start.UnixMilli(), end.UnixMilli()
	grid := sensorGrid{start: from, end: to, step: (7 * 24 * time.Hour).Milliseconds()}
	level := "weekly"
	switch {
	case hours <= 48:
		level, grid.step = "15m", (15 * time.Minute).Milliseconds()
	case hours <= 8*24:
		level, grid.step = "hourly", time.Hour.Milliseconds()
	case hours <= 120*24:
		level, grid.loc, grid.days = "daily", jstimezone.Location(key.timezone), map[time.Time]int64{}
	}

	var points []sensorPoint
	if level == "15m" {
		samples, _, err := b.sensorSamples(ctx, eui, key.channel, from, to, sensorHistoryMaxRows)
		if err != nil {
			return jsvalue.Value{}, err
		}
		// The reference pools these rows without its duplicate rule.
		slices.SortStableFunc(samples, func(a, b sensorSample) int { return cmp.Compare(a.at, b.at) })
		points = sensorBucketPoints(samples, grid, nil, key.channel)
	} else {
		loc := jstimezone.Location(key.timezone)
		year, month, day := end.In(loc).Date()
		today := zoneEnvDayStart(time.Date(year, month, day, 0, 0, 0, 0, time.UTC), loc).UnixMilli()
		split := min(max(today, from), to)
		read := 0
		if split > from {
			before := grid
			before.end = split
			retained, err := b.retainedSensorRollups(ctx, eui, key, level, before)
			if err != nil {
				return jsvalue.Value{}, err
			}
			for _, row := range retained {
				value, ok := sensorHistoryNumber(row.Get("latest_value"))
				if !ok {
					value, ok = sensorHistoryNumber(row.Get("mean_value"))
				}
				if ok && sensorRollupSamples(row) > 0 {
					points = append(points, sensorPoint{row.Get("bucket_start").MustString(), value})
				}
			}
			// One read spans the first to the last bucket without a rollup.
			first := from
			for first < split {
				if _, stored := retained[first]; !stored {
					break
				}
				_, first = before.bucket(first)
			}
			if first < split {
				last, until := before.bucket(split - 1)
				for {
					if _, stored := retained[last]; !stored {
						break
					}
					last, until = before.bucket(last - 1)
				}
				samples, n, err := b.sensorSamples(ctx, eui, key.channel, first, until, sensorHistoryMaxRows)
				if err != nil {
					return jsvalue.Value{}, err
				}
				read = n
				gap := before
				gap.start, gap.end = first, until
				points = append(points, sensorBucketPoints(sensorLatestPerInstant(samples), gap, retained, key.channel)...)
			}
		}
		if split < to {
			// A spent budget refuses even a day without rows.
			if read >= sensorHistoryMaxRows {
				return jsvalue.Value{}, errSensorHistoryLimit
			}
			samples, _, err := b.sensorSamples(ctx, eui, key.channel, split, to, sensorHistoryMaxRows-read)
			if err != nil {
				return jsvalue.Value{}, err
			}
			live := grid
			live.start = split
			points = append(points, sensorBucketPoints(sensorLatestPerInstant(samples), live, nil, key.channel)...)
		}
	}

	slices.SortStableFunc(points, func(a, b sensorPoint) int { return strings.Compare(a.t, b.t) })
	out := make([]jsvalue.Value, 0, len(points))
	for _, point := range points {
		out = append(out, jsvalue.Obj(
			jsvalue.Property("t", jsvalue.Str(point.t)),
			jsvalue.Property("value", jsvalue.Num(point.value)),
		))
	}
	return jsvalue.Arr(out...), nil
}
