package main

// POST /api/history/rollups/run and the 02:00 History Rollup Schedule of
// 86d3e16c: history-rollups-admin-write-guard, history-rollup-tick-fn and
// osi-history-helper's runRollupJob. Both entry points upsert the pooled and
// per-source hourly, daily and weekly rows of every live zone's cards, then
// write the completed local day's CSV files and rotate the old ones. The
// buckets, cadence coverage and CSV rows are those of the history card and
// export readers.
//
// Differences from the flow:
//   - A zone's export folder must be one plain path element, and no symlink
//     may lead out of it. The reference joins zone_uuid as it is.
//   - One read per card covers all three levels, and all-null columns are not
//     probed first. The stored rows are the same.
//   - A file system error's text is Go's, not Node's.

import (
	"bufio"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"log"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"osi-edge/internal/auth"
	"osi-edge/internal/httpbody"
	"osi-edge/internal/jsdate"
	"osi-edge/internal/jstimezone"
	"osi-edge/internal/jsvalue"
)

// historyRollupCron is the inject node's id, the wake source's name.
const historyRollupCron = "history-rollups-schedule"

func init() {
	registerWithCatch("POST", "/api/history/rollups/run", (*backend).runHistoryRollups, historyRouterCatch)
	registerCalendarTimer(historyRollupCron, func(after time.Time) time.Time {
		return cronosDailyNext(after, dailyScheduleLocation(), 2, 0)
	}, (*backend).historyRollupTick)
}

var historyRollupLevels = []struct {
	name   string
	window time.Duration
}{
	{"hourly", 8 * 24 * time.Hour},
	{"daily", 120 * 24 * time.Hour},
	{"weekly", 370 * 24 * time.Hour},
}

var historyRollupDayFile = regexp.MustCompile(`^(\d{4}-\d{2}-\d{2})\.csv$`)

// runtimeExportDir is 0.9's export folder on a device; see exportGuard.
func runtimeExportDir() string {
	return exportGuard{
		testHooks: os.Getenv("OSI_EDGE_TEST_HOOKS") == "1",
		inTest:    testing.Testing, getenv: os.Getenv, stat: os.Stat,
	}.dir()
}

func (b *backend) runHistoryRollups(w http.ResponseWriter, r *http.Request, _ params, _ httpbody.Body) {
	header := r.Header.Get("Authorization")
	// Node-RED finishes the job when the client goes away.
	ctx := context.WithoutCancel(r.Context())
	now := eventTraceNow()
	// The scoped guard answers {message}; the tick node's own check {error}.
	if scopedAccess() {
		if status, text := b.adminReadRefusal(ctx, header, now); status != 0 {
			respond(w, status, jsvalue.Property("message", jsvalue.Str(text)))
			return
		}
	}
	if status, text := b.historyRollupBearer(header, now.UnixMilli()); status != 0 {
		historyError(w, status, text)
		return
	}
	b.writes.RLock()
	defer b.writes.RUnlock()
	fields, err := b.historyRollupJob(ctx, now)
	if err != nil {
		historyError(w, 500, zoneDBMessage(err))
		return
	}
	respond(w, 200, append([]jsvalue.Field{jsvalue.Property("success", jsvalue.Bool(true))}, fields...)...)
}

// adminReadRefusal is the Admin Read Guard nodes' check (osi-scope-helper
// authorizeAdminRead) as their catch reports it: the status and message, or
// 0 when the token names an enabled admin.
func (b *backend) adminReadRefusal(ctx context.Context, header string, now time.Time) (int, string) {
	session, failure := auth.VerifyBearer(header, now.UnixMilli(), b.authSecret)
	if failure != nil {
		// authorizeAdminRead reads a signed null payload as invalid.
		if signedNullPayload(failure) {
			return 401, "Invalid token"
		}
		return failure.Status, failure.Message
	}
	if problem := b.assertSettingsAdmin(ctx, session); problem != nil {
		if problem.status == http.StatusForbidden {
			return problem.status, "Forbidden"
		}
		return problem.status, problem.message
	}
	return 0, ""
}

// historyRollupBearer is the tick node's verifyBearer: the signature and exp
// only, whatever else the payload says. status is 0 when the token passes.
func (b *backend) historyRollupBearer(header string, now int64) (status int, text string) {
	payload, failure := auth.VerifyBearerPayload(header, b.authSecret)
	if failure != nil {
		if signedNullPayload(failure) {
			return 500, "Cannot read properties of null (reading 'exp')"
		}
		return failure.Status, failure.Message
	}
	if exp := payload.Get("exp"); exp.Truthy() {
		at, err := exp.CoerceNumber()
		if err != nil {
			return 500, err.Error()
		}
		if at != 0 && float64(now) > at {
			return 401, "Token expired"
		}
	}
	return 0, ""
}

func (b *backend) historyRollupTick(ctx context.Context) error {
	if _, err := b.historyRollupJob(ctx, eventTraceNow()); err != nil {
		log.Print("[history-rollups] " + zoneDBMessage(err))
	}
	return nil
}

type historyRollupCounts struct{ cards, buckets, csvZones, csvRows int }

// historyRollupJob is runRollupJob: the summary of one run at now. A zone's
// failure is listed and the next zone still runs.
func (b *backend) historyRollupJob(ctx context.Context, now time.Time) ([]jsvalue.Field, error) {
	started := time.Now()
	zones, err := analysisChannelsRows(ctx, b.db, "SELECT id, name, zone_uuid, timezone FROM irrigation_zones WHERE deleted_at IS NULL")
	if err != nil {
		return nil, err
	}
	var counts historyRollupCounts
	failures := []jsvalue.Value{}
	for _, zone := range zones {
		if err := b.historyRollupZone(ctx, zone, now, &counts); err != nil {
			failures = append(failures, jsvalue.Obj(
				jsvalue.Property("zoneId", zone["id"].json()),
				jsvalue.Property("message", jsvalue.Str(zoneDBMessage(err))),
			))
		}
	}
	number := func(key string, n int) jsvalue.Field { return jsvalue.Property(key, jsvalue.Num(float64(n))) }
	fields := []jsvalue.Field{
		jsvalue.Property("generatedAt", jsvalue.Str(jsdate.ISOString(now))),
		number("zones", len(zones)),
		number("cardsProcessed", counts.cards),
		number("bucketsUpserted", counts.buckets),
		number("csvZonesWritten", counts.csvZones),
		number("csvRowsWritten", counts.csvRows),
		jsvalue.Property("errors", jsvalue.Arr(failures...)),
		number("durationMs", int(time.Since(started).Milliseconds())),
	}
	if line, err := jsvalue.Stringify(jsvalue.Obj(fields...)); err != nil {
		log.Printf("[history-rollups] summary: %v", err)
	} else {
		log.Print("[history-rollups] " + string(line))
	}
	return fields, nil
}

// historyLocalDayStart is startOfLocalDayMs.
func historyLocalDayStart(now time.Time, loc *time.Location) int64 {
	year, month, day := now.In(loc).Date()
	return zoneEnvDayStart(time.Date(year, month, day, 0, 0, 0, 0, time.UTC), loc).UnixMilli()
}

func (b *backend) historyRollupZone(ctx context.Context, zone analysisChannelsRow, now time.Time, counts *historyRollupCounts) error {
	devices, err := analysisChannelsDevices(ctx, b.db, " AND d.irrigation_zone_id = ?", zone["id"].arg())
	if err != nil {
		return err
	}
	timezone := historyZoneName(zone["timezone"].orString(""))
	loc := jstimezone.Location(timezone)
	today := historyLocalDayStart(now, loc)
	for _, card := range historyZoneCards(jsvalue.Trim(zone["zone_uuid"].orString("")), devices) {
		if err := b.historyRollupCard(ctx, zone, card, timezone, today, now.UnixMilli(), counts); err != nil {
			return err
		}
	}
	if b.exportDir == "" {
		return nil
	}
	return b.historyRollupExport(ctx, zone, loc, now, counts)
}

// historyRollupSWT3 is isLsn50Swt3Eligible.
func historyRollupSWT3(device analysisChannelsRow) bool {
	return upperTrim(device["type_id"].orString("")) != "DRAGINO_LSN50" || device.flag("chameleon_enabled", "chameleonEnabled")
}

func historyRollupChannels(channels []historyExportChannel, swt3 bool) []historyExportChannel {
	if swt3 {
		return channels
	}
	return slices.DeleteFunc(slices.Clone(channels), func(channel historyExportChannel) bool { return channel.id == "swt_3" })
}

// historyRollupCard writes one card's rows: under the card's own key the
// pooled sources (or the only source's aggregates), then each source under its
// source key. The windows end at the zone's today.
func (b *backend) historyRollupCard(ctx context.Context, zone analysisChannelsRow, card historyCard, timezone string, today, now int64, counts *historyRollupCounts) error {
	var euis []any
	noSWT3 := map[string]bool{}
	anySWT3 := false
	for _, device := range card.sources {
		swt3 := historyRollupSWT3(device)
		anySWT3 = anySWT3 || swt3
		if eui := device.eui(); eui != "" {
			if !slices.Contains(euis, any(eui)) {
				euis = append(euis, eui)
			}
			noSWT3[eui] = !swt3
		}
	}
	// The irrigation card has no device_data channel.
	channels := historyRollupChannels(historyExportChannels[card.kind], anySWT3)
	if len(channels) == 0 || len(euis) == 0 {
		return nil
	}
	counts.cards++

	var key string
	switch card.kind {
	case "soil":
		key = "root-zone"
	case "environment":
		key = "microclimate"
	default:
		key = card.kind + "-src-" + analysisChannelsHash(card.sources[0].eui(), 12)
	}
	start := today - historyRollupLevels[len(historyRollupLevels)-1].window.Milliseconds()
	rows, err := b.historyRollupRows(ctx, channels, euis, noSWT3, start, today)
	if err != nil {
		return err
	}
	for _, level := range historyRollupLevels {
		window := historyWindow{level.name, timezone, today - level.window.Milliseconds(), today, now}
		within := rows[sort.Search(len(rows), func(i int) bool { return rows[i].at >= window.start }):]
		single := len(card.sources) == 1
		var points [][]historyPoint
		if single {
			points = historyRollupSource(within, channels, channels, card.sources[0], window)
		} else {
			points = historyRollupPooled(within, channels, card.sources, window)
		}
		n, err := b.historyRollupUpsert(ctx, zone["id"].arg(), card.kind, key, level.name, channels, points)
		if err != nil {
			return err
		}
		counts.buckets += n
		for _, device := range card.sources {
			eui := device.eui()
			if eui == "" {
				continue
			}
			own := historyRollupChannels(channels, historyRollupSWT3(device))
			n, err := b.historyRollupUpsert(ctx, zone["id"].arg(), card.kind, card.kind+"-src-"+analysisChannelsHash(eui, 12),
				level.name, own, historyRollupSource(within, channels, own, device, window))
			if err != nil {
				return err
			}
			counts.buckets += n
		}
	}
	return nil
}

// historyRollupRows reads the card's rows in [start, end) in instant order,
// keeping recorded_at text and id order within one instant. values follows
// channels.
func (b *backend) historyRollupRows(ctx context.Context, channels []historyExportChannel, euis []any, noSWT3 map[string]bool, start, end int64) ([]historyRow, error) {
	fields := historyExportFields(channels)
	within, bounds := rainRangeSQL("recorded_at", time.UnixMilli(start).UTC(), time.UnixMilli(end).UTC(), false)
	found, err := b.db.QueryContext(ctx, "SELECT id, deveui, recorded_at, "+strings.Join(fields, ", ")+
		" FROM device_data WHERE deveui IN ("+analysisChannelsPlaceholders(len(euis))+") AND "+within+
		" ORDER BY recorded_at ASC, id ASC", append(slices.Clone(euis), bounds...)...)
	if err != nil {
		return nil, err
	}
	defer found.Close()
	cells := make([]storedValue, 3+len(fields))
	dest := make([]any, len(cells))
	for i := range cells {
		dest[i] = &cells[i]
	}
	var rows []historyRow
	for found.Next() {
		if err := found.Scan(dest...); err != nil {
			return nil, err
		}
		parsed, ok := parseRecordedAtMs(cells[2].json())
		at := parsed.UnixMilli()
		if !ok || at < start || at >= end {
			continue
		}
		row := historyRow{eui: cells[1].jsString(), at: at, id: cells[0].number(), values: make([]float64, len(channels))}
		for c, channel := range channels {
			row.values[c] = math.NaN()
			if channel.id == "swt_3" && noSWT3[row.eui] {
				continue
			}
			for _, field := range channel.fields {
				if value, ok := sensorHistoryNumber(cells[3+slices.Index(fields, field)].json()); ok {
					row.values[c] = value
					break
				}
			}
		}
		rows = append(rows, row)
	}
	if err := found.Err(); err != nil {
		return nil, err
	}
	slices.SortStableFunc(rows, func(a, b historyRow) int { return cmp.Compare(a.at, b.at) })
	return rows, nil
}

// historyRollupSource is sourceRollupBuckets: one source's rows, the highest
// id winning an instant, with each channel's own cadence coverage. rows' values
// follow channels; the points follow only.
func historyRollupSource(rows []historyRow, channels, only []historyExportChannel, device analysisChannelsRow, window historyWindow) [][]historyPoint {
	own := historySourceRows(rows, device.eui())
	points := make([][]historyPoint, len(only))
	for i, channel := range only {
		c := slices.IndexFunc(channels, func(other historyExportChannel) bool { return other.id == channel.id })
		points[i] = historySourcePoints(own, c, channel.id, window, false)
	}
	return points
}

// historyRollupPooled is aggregateRowsPooled over a card's sources: duplicates
// are counted, and a bucket has one coverage for all channels, unknown when any
// source lacks a cadence on any channel it could report.
func historyRollupPooled(rows []historyRow, channels []historyExportChannel, devices []analysisChannelsRow, window historyWindow) [][]historyPoint {
	var cadences []float64
	seen := map[string]bool{}
	for _, device := range devices {
		eui := device.eui()
		// normalizeSourceKey: the EUI, else the trimmed stored text.
		key := cmp.Or(eui, jsvalue.Trim(device["deveui"].orString("")))
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true
		var own []historyRow
		for _, row := range rows {
			if eui != "" && row.eui == eui {
				own = append(own, row)
			}
		}
		swt3 := historyRollupSWT3(device)
		for c, channel := range channels {
			times := historyTimes(own, c)
			if len(times) > 0 || channel.id != "swt_3" || swt3 {
				cadences = append(cadences, historyCadence(times, window.end))
			}
		}
	}
	points := make([][]historyPoint, len(channels))
	for c, channel := range channels {
		points[c] = historySourcePoints(rows, c, channel.id, window, true)
	}
	for g, bucket := range historyBuckets(window.level, window.timezone, window.start, window.end, math.MaxInt) {
		observed := 0
		for c := range channels {
			observed += int(points[c][g].count)
		}
		coverage, confidence := historyCoverage(cadences, observed, historyElapsed(bucket[0], bucket[1], window.now))
		for c := range channels {
			points[c][g].coverage, points[c][g].confidence = coverage, confidence
		}
	}
	return points
}

const historyRollupUpsertSQL = `INSERT INTO history_channel_rollups (zone_id,card_type,logical_source_key,channel_id,bucket_level,bucket_start,bucket_end,min_value,max_value,mean_value,median_value,latest_value,dominant_status,coverage_pct,coverage_confidence,sample_count,event_count,threshold_crossing_count,unit)
VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
ON CONFLICT(zone_id,card_type,logical_source_key,channel_id,bucket_level,bucket_start) DO UPDATE SET bucket_end=excluded.bucket_end, min_value=excluded.min_value, max_value=excluded.max_value, mean_value=excluded.mean_value, median_value=excluded.median_value, latest_value=excluded.latest_value, dominant_status=excluded.dominant_status, coverage_pct=excluded.coverage_pct, coverage_confidence=excluded.coverage_confidence, sample_count=excluded.sample_count, event_count=excluded.event_count, threshold_crossing_count=excluded.threshold_crossing_count, unit=excluded.unit`

// historyRollupUpsert is upsertRollups over the buckets with samples, in grid
// then channel order, one statement each. It counts only a complete batch.
func (b *backend) historyRollupUpsert(ctx context.Context, zoneID any, card, key, level string, channels []historyExportChannel, points [][]historyPoint) (int, error) {
	if len(points) == 0 {
		return 0, nil
	}
	number := func(value float64) any {
		if math.IsNaN(value) {
			return nil
		}
		return value
	}
	count := 0
	for g := range points[0] {
		for c, channel := range channels {
			p := points[c][g]
			if p.count == 0 {
				continue
			}
			var unit any
			if channel.unit != "" {
				unit = channel.unit
			}
			if _, err := b.db.ExecContext(ctx, historyRollupUpsertSQL, zoneID, card, key, channel.id, level, p.t, p.end,
				number(p.min), number(p.max), number(p.mean), number(p.median), number(p.latest), nil,
				number(p.coverage), p.confidence, int64(p.count), 0, 0, unit); err != nil {
				return 0, err
			}
			count++
		}
	}
	return count, nil
}

// historyRollupExport is buildZoneCsvRows, writeZoneCsv and rotateZoneCsv for
// the local day that ended at the zone's last midnight. The files are
// persistent artifacts, so the request budgets do not apply.
func (b *backend) historyRollupExport(ctx context.Context, zone analysisChannelsRow, loc *time.Location, now time.Time, counts *historyRollupCounts) error {
	dayEnd := historyLocalDayStart(now, loc)
	day := time.UnixMilli(dayEnd - 1).In(loc).Format("2006-01-02")
	scope, err := b.historyExportScope(ctx, zone["id"].number(), nil, historyExportQuery{
		granularity: "raw", from: day, to: day, site: historyExportSite(), now: time.UnixMilli(dayEnd),
	}, false)
	if err != nil {
		return err
	}
	budget := newHistoryFileBudget()
	if err := b.historyExportPresence(ctx, scope, budget); err != nil {
		return err
	}
	var lines [3][]historyExportLine
	for i, granularity := range []string{"raw", "hourly", "daily"} {
		if lines[i], err = b.historyExportRows(ctx, scope, budget, granularity); err != nil {
			return err
		}
	}

	name := zone["zone_uuid"]
	if !name.truthy() {
		name = zone["id"]
	}
	folder := jsvalue.Trim(name.jsString())
	if folder == "" {
		return errors.New("writeZoneCsv requires zone.zone_uuid")
	}
	if folder == "." || folder == ".." || folder != filepath.Base(folder) || strings.ContainsAny(folder, "/\x00") {
		return errors.New("writeZoneCsv refuses the zone_uuid as a folder name")
	}
	files, err := openHistoryZoneFolder(b.exportDir, folder)
	if err != nil {
		return err
	}
	defer files.Close()

	// Raw and hourly succeed independently of a malformed old daily file.
	for i, sub := range []string{"raw", "hourly"} {
		if err := replaceHistoryFile(files, sub+"/"+day+".csv", func(out *bufio.Writer) error {
			out.WriteString(historyExportHeader)
			for _, line := range lines[i] {
				out.WriteString(line.text)
			}
			return nil
		}); err != nil {
			return err
		}
	}
	if err := b.rewriteHistoryDaily(files, loc, day, lines[2]); err != nil {
		return err
	}
	if err := rotateHistoryFiles(files, now); err != nil {
		return err
	}
	counts.csvZones++
	counts.csvRows += len(lines[0]) + len(lines[1]) + len(lines[2])
	return nil
}

// openHistoryZoneFolder creates the zone's folders and confines every later
// access to them: os.Root refuses a symlink that leads outside.
func openHistoryZoneFolder(exportDir, folder string) (*os.Root, error) {
	if err := os.MkdirAll(exportDir, 0o777); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(exportDir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	if err := root.MkdirAll(folder, 0o777); err != nil {
		return nil, err
	}
	// A link to a sibling zone would let this job replace its files.
	info, err := root.Lstat(folder)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, errors.New("history export requires a zone directory")
	}
	files, err := root.OpenRoot(folder)
	if err != nil {
		return nil, err
	}
	for _, sub := range []string{"raw", "hourly"} {
		if err := files.MkdirAll(sub, 0o777); err != nil {
			files.Close()
			return nil, err
		}
	}
	return files, nil
}

// replaceHistoryFile writes a new file beside name and renames it over name.
func replaceHistoryFile(files *os.Root, name string, write func(*bufio.Writer) error) (err error) {
	var random [8]byte
	rand.Read(random[:])
	temp := name + ".tmp-" + strconv.Itoa(os.Getpid()) + "-" + hex.EncodeToString(random[:])
	file, err := files.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o666)
	if err != nil {
		return err
	}
	defer func() {
		if err == nil {
			return
		}
		file.Close()
		if removeErr := files.Remove(temp); removeErr != nil {
			log.Printf("[history-rollups] remove temporary file: %v", removeErr)
		}
	}()
	out := bufio.NewWriter(file)
	if err := write(out); err != nil {
		return err
	}
	if err := out.Flush(); err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return files.Rename(temp, name)
}

// rewriteHistoryDaily keeps the other days of daily.csv and appends day's
// rows. One lock covers the read and the rename, so a manual run and the
// schedule cannot rename over each other's result.
func (b *backend) rewriteHistoryDaily(files *os.Root, loc *time.Location, day string, lines []historyExportLine) error {
	b.exportDaily.Lock()
	defer b.exportDaily.Unlock()
	return replaceHistoryFile(files, "daily.csv", func(out *bufio.Writer) error {
		out.WriteString(historyExportHeader)
		old, err := files.Open("daily.csv")
		switch {
		case errors.Is(err, fs.ErrNotExist):
		case err != nil:
			return err
		default:
			defer old.Close()
			header := true
			err := historyCSVRecords(old, func(record string) error {
				if header {
					header = false
					return nil
				}
				at, ok := parseRecordedAtMs(jsvalue.Str(historyCSVFirstCell(record)))
				if !ok || at.In(loc).Format("2006-01-02") != day {
					out.WriteString(record)
					out.WriteByte('\n')
				}
				return nil
			})
			if err != nil {
				return err
			}
		}
		for _, line := range lines {
			out.WriteString(line.text)
		}
		return nil
	})
}

// historyCSVRecords is exportLimits.records: the non-empty records without
// their line ends, a line break inside quotes kept.
func historyCSVRecords(r io.Reader, keep func(string) error) error {
	in := bufio.NewReader(r)
	if start, _ := in.Peek(3); string(start) == "\uFEFF" {
		in.Discard(3)
	}
	var record []byte
	quoted, skipLF := false, false
	for {
		c, err := in.ReadByte()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if skipLF {
			skipLF = false
			if c == '\n' {
				continue
			}
		}
		if c == '"' {
			quoted = !quoted
		} else if !quoted && (c == '\r' || c == '\n') {
			if len(record) > 0 {
				if err := keep(string(record)); err != nil {
					return err
				}
			}
			record = record[:0]
			skipLF = c == '\r'
			continue
		}
		record = append(record, c)
	}
	if quoted {
		return errors.New("daily CSV contains an unterminated quoted field")
	}
	if len(record) > 0 {
		return keep(string(record))
	}
	return nil
}

var historyCSVCell = regexp.MustCompile(`^("(?:[^"]|"")*"|[^,]*)(?:,|$)`)

// historyCSVFirstCell is exportLimits.firstCell.
func historyCSVFirstCell(record string) string {
	match := historyCSVCell.FindStringSubmatch(record)
	if match == nil {
		return ""
	}
	cell := match[1]
	if !strings.HasPrefix(cell, `"`) {
		return cell
	}
	if len(cell) < 2 {
		return ""
	}
	return strings.ReplaceAll(cell[1:len(cell)-1], `""`, `"`)
}

// rotateHistoryFiles is rotateZoneCsv: raw and hourly days before the UTC
// date HISTORY_CSV_RAW_RETENTION_DAYS (default 90) before now are removed.
func rotateHistoryFiles(files *os.Root, now time.Time) error {
	days := jsvalue.Str(os.Getenv("HISTORY_CSV_RAW_RETENTION_DAYS")).MustNumber()
	if days == 0 || math.IsNaN(days) {
		days = 90
	}
	at := float64(now.UnixMilli()) - max(0, days)*24*60*60*1000
	if math.Abs(at) > 8.64e15 {
		return errors.New("Invalid time value")
	}
	cutoff := jsdate.ISOString(time.UnixMilli(int64(at)))[:10]
	for _, sub := range []string{"raw", "hourly"} {
		dir, err := files.Open(sub)
		if err != nil {
			return err
		}
		entries, err := dir.ReadDir(-1)
		dir.Close()
		if err != nil {
			return err
		}
		for _, entry := range entries {
			match := historyRollupDayFile.FindStringSubmatch(entry.Name())
			if match == nil || match[1] >= cutoff {
				continue
			}
			if entry.IsDir() {
				return errors.New("rotateZoneCsv: " + sub + "/" + entry.Name() + " is a directory")
			}
			// A symlink is removed, never what it points at.
			if err := files.Remove(sub + "/" + entry.Name()); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
		}
	}
	return nil
}

// deviceExportDir is runRollupJob's default exportDir.
const deviceExportDir = "/data/exports"

// exportGuard chooses the export folder. An alternate data root (tests and
// the harness) keeps the files below it. Without one, only an OpenWrt device
// gets deviceExportDir: a Go test binary, test hooks or any other host get
// "", which writes no files.
type exportGuard struct {
	testHooks bool
	inTest    func() bool
	getenv    func(string) string
	stat      func(string) (os.FileInfo, error)
}

func (g exportGuard) dir() string {
	if root := g.getenv("OSI_EDGE_DATA_ROOT"); root != "" {
		if !filepath.IsAbs(root) || filepath.Clean(root) == "/" {
			return ""
		}
		return filepath.Join(root, deviceExportDir)
	}
	if g.testHooks || g.inTest() {
		return ""
	}
	if _, err := g.stat(openwrtRelease); err != nil {
		return ""
	}
	return deviceExportDir
}
