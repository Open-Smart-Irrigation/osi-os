package main

// The card path of osi-history-helper's aggregateDeviceData at 86d3e16c: one
// series per source device and channel, raw or bucketed, with retained
// source-keyed rollups, recovery of the missing buckets, today's live rows,
// cadence coverage and the point and raw row limits. The bucket grid, the
// duplicate rule and the retained-rollup preference are those of
// sensor_history_long.go; unlike it, every bucket of the grid is listed.
// Only the requested devices are read.

import (
	"cmp"
	"context"
	"math"
	"slices"
	"strings"
	"time"

	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsnum"
	"osi-edge/internal/jstimezone"
	"osi-edge/internal/jsvalue"
)

type historyChannel struct{ id, label, unit string }

func (c historyChannel) unitValue() jsvalue.Value {
	if c.unit == "" {
		return jsvalue.Nil()
	}
	return jsvalue.Str(c.unit)
}

// historyChannels are the router's CARD_CONFIG channels. Each reads its own
// device_data column; nothing else reaches the SQL.
var historyChannels = map[string][]historyChannel{
	"soil": {{"swt_1", "SWT 1", "kPa"}, {"swt_2", "SWT 2", "kPa"}, {"swt_3", "SWT 3", "kPa"}},
	"dendro": {
		{"dendro_stem_change_um", "Stem Change", "um"}, {"dendro_delta_mm", "Delta", "mm"},
		{"dendro_ratio", "Ratio", ""}, {"dendro_position_mm", "Position", "mm"},
	},
	"environment": {
		{"ambient_temperature", "Ambient Temperature", "C"}, {"ext_temperature_c", "External Temperature", "C"},
		{"relative_humidity", "Relative Humidity", "%"}, {"light_lux", "Light", "lux"},
		{"rain_mm_per_hour", "Rain Rate", "mm/h"},
	},
}

var historyBucketSteps = map[string]time.Duration{
	"15m": 15 * time.Minute, "hourly": time.Hour, "daily": 24 * time.Hour, "weekly": 7 * 24 * time.Hour,
}

// historySource is one source device. index is its place in the card's source
// list, which names an unnamed device.
type historySource struct {
	device   analysisChannelsRow
	eui, id  string
	index    int
	swt3     bool
	supports []bool
}

// historyCardChannelSources lists the card's channels, without SWT3 when no
// source can have it, and which of them each source supports.
func historyCardChannelSources(kind string, devices []analysisChannelsRow) ([]historyChannel, []historySource) {
	var sources []historySource
	seen := map[string]bool{}
	anySWT3 := false
	for index, device := range devices {
		eui := device.eui()
		if eui == "" || seen[eui] {
			continue
		}
		seen[eui] = true
		// isLsn50Swt3Eligible.
		swt3 := upperTrim(device["type_id"].orString("")) != "DRAGINO_LSN50" ||
			device.flag("chameleon_enabled", "chameleonEnabled")
		anySWT3 = anySWT3 || swt3
		sources = append(sources, historySource{device: device, eui: eui, id: "device-" + analysisChannelsHash(eui, 12), index: index, swt3: swt3})
	}
	channels := historyChannels[kind]
	if !anySWT3 {
		channels = slices.DeleteFunc(slices.Clone(channels), func(channel historyChannel) bool { return channel.id == "swt_3" })
	}
	for i := range sources {
		source := &sources[i]
		// deviceFamilySupportsChannel: soil and environment cards only, and
		// a device without a type or without a family keeps every channel.
		var family []string
		limited := false
		if (kind == "soil" || kind == "environment") && upperTrim(source.device["type_id"].orString("")) != "" {
			for _, entry := range source.device.describeAnalysisChannels().families {
				if entry.Card == kind {
					family, limited = entry.Keys, true
					break
				}
			}
		}
		source.supports = make([]bool, len(channels))
		for c, channel := range channels {
			source.supports[c] = (channel.id != "swt_3" || source.swt3) &&
				(!limited || slices.Contains(family, channel.id))
		}
	}
	return channels, sources
}

// historyRow is one device_data row. values follows the channel list; NaN is
// a missing value.
type historyRow struct {
	eui    string
	at     int64
	id     float64
	values []float64
}

// historyCardRows reads the sources' rows in [start, end). read counts the
// rows the query returned; over limit it returns none.
func (b *backend) historyCardRows(ctx context.Context, channels []historyChannel, sources []historySource, start, end int64, limit int) (rows []historyRow, read int, err error) {
	if len(sources) == 0 || len(channels) == 0 {
		return nil, 0, nil
	}
	columns := make([]string, len(channels))
	for i, channel := range channels {
		columns[i] = channel.id
	}
	var args []any
	byEUI := map[string]historySource{}
	for _, source := range sources {
		args = append(args, source.eui)
		byEUI[source.eui] = source
	}
	within, bounds := rainRangeSQL("recorded_at", time.UnixMilli(start).UTC(), time.UnixMilli(end).UTC(), false)
	args = append(append(args, bounds...), limit+1)
	found, err := queryValues(ctx, b.db, "SELECT id, deveui, recorded_at, "+strings.Join(columns, ", ")+
		" FROM device_data WHERE deveui IN ("+analysisChannelsPlaceholders(len(sources))+") AND "+within+
		" ORDER BY deveui ASC, recorded_at ASC, id ASC LIMIT ?", args...)
	if err != nil || len(found) > limit {
		return nil, len(found), err
	}
	for _, value := range found {
		parsed, ok := parseRecordedAtMs(value.Get("recorded_at"))
		at := parsed.UnixMilli()
		source, listed := byEUI[rainHistoryEUI(value.Get("deveui").MustString())]
		if !ok || !listed || at < start || at >= end {
			continue
		}
		row := historyRow{eui: source.eui, at: at, id: value.Get("id").MustNumber(), values: make([]float64, len(channels))}
		for c, channel := range channels {
			row.values[c] = math.NaN()
			// A source without SWT3 never contributes one, even pooled.
			if channel.id == "swt_3" && !source.swt3 {
				continue
			}
			if number, present := sensorHistoryNumber(value.Get(channel.id)); present {
				row.values[c] = number
			}
		}
		rows = append(rows, row)
	}
	slices.SortStableFunc(rows, func(a, b historyRow) int { return cmp.Compare(a.at, b.at) })
	return rows, len(found), nil
}

// historySourceRows is sourcePartitions for one device: its rows in time
// order, the highest id winning an instant even without a value.
func historySourceRows(rows []historyRow, eui string) []historyRow {
	var own []historyRow
	for _, row := range rows {
		if row.eui == eui {
			own = append(own, row)
		}
	}
	slices.SortStableFunc(own, func(a, b historyRow) int { return cmp.Or(cmp.Compare(a.at, b.at), cmp.Compare(a.id, b.id)) })
	latest := own[:0]
	for i, row := range own {
		if i+1 == len(own) || own[i+1].at != row.at {
			latest = append(latest, row)
		}
	}
	return latest
}

// historyTimes are the instants, in order, at which a channel has a value.
func historyTimes(rows []historyRow, channel int) []int64 {
	var times []int64
	for _, row := range rows {
		if !math.IsNaN(row.values[channel]) {
			times = append(times, row.at)
		}
	}
	return times
}

// historyCadence is cadenceFromTimes: the median positive step in seconds over
// the week before the range's end, or 0 when unknown. times are in order.
func historyCadence(times []int64, reference int64) float64 {
	const week = 7 * 24 * 60 * 60 * 1000
	var deltas []float64
	previous, has := int64(0), false
	for _, at := range times {
		if at < reference-week || at > reference {
			continue
		}
		if has && at > previous {
			deltas = append(deltas, float64(at-previous)/1000)
		}
		previous, has = at, true
	}
	median := historyMedian(deltas)
	if !(median > 0) {
		return 0
	}
	return jsnum.Round(median)
}

func historyMedian(values []float64) float64 {
	if len(values) == 0 {
		return math.NaN()
	}
	sorted := slices.Clone(values)
	slices.Sort(sorted)
	middle := len(sorted) / 2
	if len(sorted)%2 == 1 {
		return sorted[middle]
	}
	return (sorted[middle-1] + sorted[middle]) / 2
}

// historyCoverage is coverageForBucket. cadences holds one entry per source
// and channel, 0 where unknown; elapsed is in seconds.
func historyCoverage(cadences []float64, observed int, elapsed float64) (float64, string) {
	confidence := "derived"
	if len(cadences) == 0 || slices.Contains(cadences, 0) {
		confidence = "unknown"
	}
	if elapsed == 0 || confidence == "unknown" {
		return math.NaN(), confidence
	}
	expected := 0.0
	for _, seconds := range cadences {
		expected += max(1, math.Ceil(elapsed/seconds))
	}
	return historyRound(min(100, float64(observed)/expected*100)), confidence
}

// historyElapsed is the past part of [start, end) in seconds: a bucket cannot
// miss samples it could not yet have received.
func historyElapsed(start, end, now int64) float64 {
	return max(0, float64(min(end, now)-start)/1000)
}

func historyGrid(level, timezone string, start, end int64) sensorGrid {
	grid := sensorGrid{start: start, end: end, step: historyBucketSteps[level].Milliseconds()}
	if level == "daily" {
		grid.loc, grid.days = jstimezone.Location(timezone), map[time.Time]int64{}
	}
	return grid
}

// historyBuckets is aggregationBuckets, stopped after limit buckets. A raw
// level has none.
func historyBuckets(level, timezone string, start, end int64, limit int) [][2]int64 {
	if historyBucketSteps[level] == 0 {
		return nil
	}
	grid := historyGrid(level, timezone, start, end)
	var buckets [][2]int64
	for from := start; from < end && len(buckets) < limit; {
		_, to := grid.bucket(from)
		if to <= from {
			to = min(end, from+grid.step)
		}
		buckets = append(buckets, [2]int64{from, to})
		from = to
	}
	return buckets
}

// historyPoint is a raw value or one bucket's statistics. NaN is a missing
// number; status and unit are set only from a stored rollup.
type historyPoint struct {
	t, end                         string
	raw                            bool
	min, max, mean, median, latest float64
	count, coverage, sum           float64 // sum: buckets only
	confidence                     string
	status, unit                   jsvalue.Value
}

func historyEmptyPoint(from, to int64) historyPoint {
	nan := math.NaN()
	return historyPoint{
		t: jsdate.ISOString(time.UnixMilli(from)), end: jsdate.ISOString(time.UnixMilli(to)),
		min: nan, max: nan, mean: nan, median: nan, latest: nan, coverage: nan, sum: nan, confidence: "unknown",
	}
}

type historyWindow struct {
	level, timezone string
	start, end, now int64
}

// historySourcePoints is aggregateRowsPooled over one source and channel.
// rows are that source's, deduplicated. When the request spans several sources
// the reference seeds every one of them into this source's cadences, so a
// bucket's coverage is then unknown.
func historySourcePoints(rows []historyRow, channel int, id string, window historyWindow, several bool) []historyPoint {
	if window.level == "raw" {
		var points []historyPoint
		for _, row := range rows {
			if value := row.values[channel]; !math.IsNaN(value) {
				points = append(points, historyPoint{t: jsdate.ISOString(time.UnixMilli(row.at)), raw: true, latest: value, mean: value})
			}
		}
		return points
	}
	cadence := 0.0
	if !several {
		cadence = historyCadence(historyTimes(rows, channel), window.end)
	}
	round := historyRound
	if strings.HasPrefix(id, "swt_") {
		round = func(value float64) float64 { return value }
	}
	buckets := historyBuckets(window.level, window.timezone, window.start, window.end, math.MaxInt)
	points := make([]historyPoint, 0, len(buckets))
	cursor := 0
	for _, bucket := range buckets {
		var values []float64
		for ; cursor < len(rows) && rows[cursor].at < bucket[1]; cursor++ {
			if value := rows[cursor].values[channel]; !math.IsNaN(value) {
				values = append(values, value)
			}
		}
		point := historyEmptyPoint(bucket[0], bucket[1])
		if len(values) > 0 {
			sum := 0.0
			for _, value := range values {
				sum += value
			}
			point.min, point.max = round(slices.Min(values)), round(slices.Max(values))
			point.mean, point.median = round(sum/float64(len(values))), round(historyMedian(values))
			point.latest, point.count = round(values[len(values)-1]), float64(len(values))
			point.sum = round(sum)
		}
		point.coverage, point.confidence = historyCoverage([]float64{cadence}, len(values), historyElapsed(bucket[0], bucket[1], window.now))
		points = append(points, point)
	}
	return points
}

// historyPooledCoverage is the card-wide coverage: every source and channel
// with data, or supported, must have a cadence. Duplicates are counted.
func historyPooledCoverage(rows []historyRow, channels []historyChannel, sources []historySource, window historyWindow) (float64, string) {
	if window.level == "raw" {
		return math.NaN(), "unknown"
	}
	var cadences []float64
	observed := 0
	for _, source := range sources {
		var own []historyRow
		for _, row := range rows {
			if row.eui == source.eui {
				own = append(own, row)
			}
		}
		for c := range channels {
			times := historyTimes(own, c)
			observed += len(times)
			if len(times) > 0 || source.supports[c] {
				cadences = append(cadences, historyCadence(times, window.end))
			}
		}
	}
	return historyCoverage(cadences, observed, historyElapsed(window.start, window.end, window.now))
}

// historySlot is one series: a source and a channel it supports.
type historySlot struct{ source, channel int }

type historyAggregate struct {
	level, source, confidence string
	coverage                  float64
	reasons                   []string
	slots                     []historySlot
	points                    [][]historyPoint
}

type historyAggregateInput struct {
	kind            string
	zoneID          any
	channels        []historyChannel
	sources         []historySource
	level, timezone string
	start, end, now int64
	rollups         bool
}

var (
	historyPointBudget = []string{"point_budget_exceeded", "select_fewer_sources_or_coarser_aggregation"}
	historyRawBudget   = []string{"raw_read_limit_exceeded", "select_fewer_sources_or_shorter_interval"}
)

func (b *backend) historyAggregateCard(ctx context.Context, in historyAggregateInput) (historyAggregate, error) {
	out := historyAggregate{level: in.level, source: "device_data", coverage: math.NaN(), confidence: "unknown"}
	for s, source := range in.sources {
		for c := range in.channels {
			if source.supports[c] {
				out.slots = append(out.slots, historySlot{s, c})
			}
		}
	}
	out.points = make([][]historyPoint, len(out.slots))
	window := historyWindow{in.level, in.timezone, in.start, in.end, in.now}
	several := len(in.sources) > 1
	unavailable := func(reasons []string) (historyAggregate, error) {
		for i, slot := range out.slots {
			out.points[i] = historySourcePoints(nil, slot.channel, in.channels[slot.channel].id, window, several)
		}
		out.coverage, out.confidence = historyPooledCoverage(nil, in.channels, in.sources, window)
		out.reasons = reasons
		return out, nil
	}
	// The preflight refuses before any read, with series that hold no points.
	if in.level != "raw" {
		buckets := len(historyBuckets(in.level, in.timezone, in.start, in.end, historyMaxPointsPerSeries+1))
		if buckets > historyMaxPointsPerSeries || buckets*len(out.slots) > historyMaxPointsTotal {
			out.reasons = historyPointBudget
			return out, nil
		}
	}
	if in.rollups {
		done, err := b.historyRolledUp(ctx, in, &out)
		if err != nil || done {
			return out, err
		}
	}

	rows, read, err := b.historyCardRows(ctx, in.channels, in.sources, in.start, in.end, sensorHistoryMaxRows)
	if err != nil {
		return out, err
	}
	if read > sensorHistoryMaxRows {
		return unavailable(historyRawBudget)
	}
	total := 0
	for i, slot := range out.slots {
		own := historySourceRows(rows, in.sources[slot.source].eui)
		out.points[i] = historySourcePoints(own, slot.channel, in.channels[slot.channel].id, window, several)
		if in.level == "raw" {
			if len(out.points[i]) > historyMaxPointsPerSeries {
				total = historyMaxPointsTotal + 1
			}
			total += len(out.points[i])
		}
	}
	if total > historyMaxPointsTotal {
		return unavailable(historyPointBudget)
	}
	out.coverage, out.confidence = historyPooledCoverage(rows, in.channels, in.sources, window)
	if in.rollups {
		out.source = "device_data_fallback"
	}
	return out, nil
}

// historyRetained is one source's rollup rows kept for the request's buckets:
// their starts in the reference's insertion order, the statistics per channel
// and each start's shared end and coverage.
type historyRetained struct {
	starts    []string
	end       map[string]string
	coverage  map[string][]float64
	confident map[string][]string
	rows      map[int]map[string]jsvalue.Value
}

// historyRetainedRollups reads the sources' own rollup rows for [start, end)
// and keeps the best one per channel and request bucket.
func (b *backend) historyRetainedRollups(ctx context.Context, in historyAggregateInput, end int64) ([]historyRetained, error) {
	retained := make([]historyRetained, len(in.sources))
	for i := range retained {
		retained[i] = historyRetained{end: map[string]string{}, coverage: map[string][]float64{},
			confident: map[string][]string{}, rows: map[int]map[string]jsvalue.Value{}}
	}
	if len(in.sources) == 0 || len(in.channels) == 0 {
		return retained, nil
	}
	buckets := historyBuckets(in.level, in.timezone, in.start, end, math.MaxInt)
	args := []any{in.zoneID, in.kind}
	for _, source := range in.sources {
		args = append(args, in.kind+"-src-"+analysisChannelsHash(source.eui, 12))
	}
	args = append(args, in.level, jsdate.ISOString(time.UnixMilli(in.start)), jsdate.ISOString(time.UnixMilli(end)))
	for _, channel := range in.channels {
		args = append(args, channel.id)
	}
	rows, err := queryValues(ctx, b.db, "SELECT * FROM history_channel_rollups WHERE zone_id = ? AND card_type = ? AND logical_source_key IN ("+
		analysisChannelsPlaceholders(len(in.sources))+") AND bucket_level = ? AND bucket_start >= ? AND bucket_start < ? AND channel_id IN ("+
		analysisChannelsPlaceholders(len(in.channels))+") ORDER BY logical_source_key ASC, bucket_start ASC, channel_id ASC", args...)
	if err != nil {
		return nil, err
	}
	for s, source := range in.sources {
		key := in.kind + "-src-" + analysisChannelsHash(source.eui, 12)
		var order []string
		grouped := map[string][]jsvalue.Value{}
		for _, row := range rows {
			if row.Get("logical_source_key").MustString() != key {
				continue
			}
			channel := row.Get("channel_id").MustString()
			if grouped[channel] == nil {
				order = append(order, channel)
			}
			grouped[channel] = append(grouped[channel], row)
		}
		kept := &retained[s]
		for _, id := range order {
			c := slices.IndexFunc(in.channels, func(channel historyChannel) bool { return channel.id == id })
			for _, bucket := range buckets {
				var best jsvalue.Value
				found := false
				for _, row := range grouped[id] {
					at, ok := sensorHistoryInstant(row.Get("bucket_start"))
					if ok && at >= bucket[0] && at < bucket[1] && (!found || betterSensorRollup(row, best)) {
						best, found = row, true
					}
				}
				if !found {
					continue
				}
				start := best.Get("bucket_start").MustString()
				if _, seen := kept.end[start]; !seen {
					kept.starts = append(kept.starts, start)
					kept.end[start] = best.Get("bucket_end").MustString()
				}
				if pct, ok := sensorHistoryNumber(best.Get("coverage_pct")); ok {
					kept.coverage[start] = append(kept.coverage[start], pct)
				}
				how := "unknown"
				if value := best.Get("coverage_confidence"); value.Truthy() {
					how = value.MustString()
				}
				kept.confident[start] = append(kept.confident[start], how)
				if kept.rows[c] == nil {
					kept.rows[c] = map[string]jsvalue.Value{}
				}
				kept.rows[c][start] = best
			}
		}
	}
	return retained, nil
}

// points is rollupRowsToResult for one channel: a point for every bucket the
// source has a row in, without statistics where this channel has none.
func (r historyRetained) points(channel int) []historyPoint {
	points := make([]historyPoint, 0, len(r.starts))
	for _, start := range r.starts {
		nan := math.NaN()
		point := historyPoint{t: start, end: r.end[start], min: nan, max: nan, mean: nan, median: nan, latest: nan, coverage: nan}
		if row, ok := r.rows[channel][start]; ok {
			number := func(name string) float64 {
				if value, ok := sensorHistoryNumber(row.Get(name)); ok {
					return value
				}
				return math.NaN()
			}
			point.min, point.max = number("min_value"), number("max_value")
			point.mean, point.median, point.latest = number("mean_value"), number("median_value"), number("latest_value")
			point.count = sensorRollupSamples(row)
			point.status, point.unit = row.Get("dominant_status"), row.Get("unit")
		}
		if values := r.coverage[start]; len(values) > 0 {
			sum := 0.0
			for _, value := range values {
				sum += value
			}
			point.coverage = historyRound(sum / float64(len(values)))
		}
		point.confidence = historyConfidence(r.confident[start])
		points = append(points, point)
	}
	return points
}

// historyConfidence is the weakest of the confidences: unknown, then derived.
func historyConfidence(values []string) string {
	switch {
	case slices.Contains(values, "unknown"):
		return "unknown"
	case slices.Contains(values, "derived"):
		return "derived"
	}
	return "configured"
}

// historyRolledUp answers the days before the zone's today from retained
// rollups and, where a bucket has none, from raw rows; today comes from raw
// rows. Both raw reads share one row limit. done is false when none of the
// three applies, and the range is then read as raw rows.
func (b *backend) historyRolledUp(ctx context.Context, in historyAggregateInput, out *historyAggregate) (done bool, err error) {
	loc := jstimezone.Location(in.timezone)
	year, month, day := time.UnixMilli(in.now).In(loc).Date()
	today := zoneEnvDayStart(time.Date(year, month, day, 0, 0, 0, 0, time.UTC), loc).UnixMilli()
	split := min(max(today, in.start), in.end)

	retained := make([]historyRetained, len(in.sources))
	recovered := make([][]historyPoint, len(out.slots))
	live := make([][]historyPoint, len(out.slots))
	missing := make([]map[string]bool, len(out.slots))
	bounds := make([][2]int64, len(out.slots))
	read, rollupRows, gaps, overflow := 0, 0, 0, false
	if split > in.start {
		retained, err = b.historyRetainedRollups(ctx, in, split)
		if err != nil {
			return false, err
		}
		for _, source := range retained {
			for _, rows := range source.rows {
				rollupRows += len(rows)
			}
		}
		buckets := historyBuckets(in.level, in.timezone, in.start, split, math.MaxInt)
		var envelope [2]int64
		for i, slot := range out.slots {
			var starts []int64
			for start := range retained[slot.source].rows[slot.channel] {
				if at, ok := sensorHistoryInstant(jsvalue.Str(start)); ok {
					starts = append(starts, at)
				}
			}
			for _, bucket := range buckets {
				if slices.ContainsFunc(starts, func(at int64) bool { return at >= bucket[0] && at < bucket[1] }) {
					continue
				}
				if missing[i] == nil {
					missing[i] = map[string]bool{}
					bounds[i][0] = bucket[0]
				}
				bounds[i][1] = bucket[1]
				missing[i][jsdate.ISOString(time.UnixMilli(bucket[0]))] = true
			}
			if missing[i] == nil {
				continue
			}
			if gaps == 0 {
				envelope = bounds[i]
			}
			envelope = [2]int64{min(envelope[0], bounds[i][0]), max(envelope[1], bounds[i][1])}
			gaps++
		}
		if gaps > 0 {
			var sources []historySource
			for s, source := range in.sources {
				for i, slot := range out.slots {
					if slot.source == s && missing[i] != nil {
						sources = append(sources, source)
						break
					}
				}
			}
			var rows []historyRow
			rows, read, err = b.historyCardRows(ctx, in.channels, sources, envelope[0], envelope[1], sensorHistoryMaxRows)
			if err != nil {
				return false, err
			}
			overflow = read > sensorHistoryMaxRows
			for i, slot := range out.slots {
				if overflow || missing[i] == nil {
					continue
				}
				var own []historyRow
				for _, row := range historySourceRows(rows, in.sources[slot.source].eui) {
					if row.at >= bounds[i][0] && row.at < bounds[i][1] {
						own = append(own, row)
					}
				}
				window := historyWindow{in.level, in.timezone, bounds[i][0], bounds[i][1], in.now}
				for _, point := range historySourcePoints(own, slot.channel, in.channels[slot.channel].id, window, false) {
					if missing[i][point.t] {
						recovered[i] = append(recovered[i], point)
					}
				}
			}
		}
	}
	trailing := split < in.end && len(in.sources) > 0
	if trailing {
		remaining := max(0, sensorHistoryMaxRows-read)
		var rows []historyRow
		tail := remaining == 0
		if !tail {
			var n int
			rows, n, err = b.historyCardRows(ctx, in.channels, in.sources, split, in.end, remaining)
			if err != nil {
				return false, err
			}
			tail = n > remaining
		}
		overflow = overflow || tail
		window := historyWindow{in.level, in.timezone, split, in.end, in.now}
		for i, slot := range out.slots {
			if !overflow {
				own := historySourceRows(rows, in.sources[slot.source].eui)
				live[i] = historySourcePoints(own, slot.channel, in.channels[slot.channel].id, window, len(in.sources) > 1)
			}
		}
	}
	if rollupRows == 0 && gaps == 0 && !trailing {
		return false, nil
	}

	switch {
	case rollupRows > 0 && trailing:
		out.source = "rollups+live"
	case rollupRows > 0:
		out.source = "history_channel_rollups"
	}
	if overflow {
		out.reasons = historyRawBudget
		return true, nil
	}
	var coverages []float64
	var confidences []string
	for i, slot := range out.slots {
		var points []historyPoint
		if in.level != "raw" {
			points = retained[slot.source].points(slot.channel)
		}
		if missing[i] != nil || trailing {
			points = append(append(points, recovered[i]...), live[i]...)
			if in.level != "raw" {
				// The later of two points with one start replaces the earlier.
				slices.SortStableFunc(points, func(a, b historyPoint) int { return strings.Compare(a.t, b.t) })
				unique := points[:0]
				for j, point := range points {
					if j+1 == len(points) || points[j+1].t != point.t {
						unique = append(unique, point)
					}
				}
				points = unique
			}
		}
		out.points[i] = points
		if in.level == "raw" {
			continue
		}
		for _, point := range points {
			if !math.IsNaN(point.coverage) {
				coverages = append(coverages, point.coverage)
			}
			confidences = append(confidences, point.confidence)
		}
	}
	if len(coverages) > 0 {
		sum := 0.0
		for _, value := range coverages {
			sum += value
		}
		out.coverage = historyRound(sum / float64(len(coverages)))
	}
	if len(confidences) > 0 {
		out.confidence = historyConfidence(confidences)
	}
	return true, nil
}
