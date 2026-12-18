package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"reflect"
	"slices"
	"testing"
)

// GET /api/history/{zones/:zoneId,gateways/:gatewayEui}/cards/:cardId/data over
// a copy of the seed database with the synthetic rows of historyCardsSeed.
// Expected values follow the History API Router at 86d3e16c by reading; no
// Node-RED recording backs them.

const (
	historyCardDataKiwi    = "device-d1506631a773"
	historyCardDataLSN50   = "device-b159117a9c08"
	historyCardDataZone    = "/api/history/zones/1/cards/"
	historyCardDataGateway = "/api/history/gateways/" + historyCardsGateway + "/cards/" + historyCardsHub + "/data"
	historyCardDataJune    = "from=2026-06-01T00:00:00.000Z&to=2026-06-04T00:00:00.000Z"
)

type historyCardDataView struct {
	CardID, CardType, View, Timezone string
	Range                            struct {
		Label, From, To string
		SeasonName      *string
	}
	Availability *struct {
		Available bool
		Reasons   []string
	}
	Aggregation struct {
		Level, BucketTimezone, BucketAlignment, Source, CoverageConfidence string
		BucketSizeSeconds, CoveragePct                                     *float64
		PointCount                                                         int
	}
	Limits struct{ Truncated bool }
	Series []struct {
		ID, SourceKey, ChannelKey, SourceLabel, Label string
		Points                                        []map[string]any
	}
	Profiles []struct {
		ID, Label, Status string
		Value             float64
	}
	Events []struct {
		ID, Label, T, Severity string
		Metadata               map[string]any
	}
	Calendar *struct {
		Days []struct {
			Date, State, CoverageConfidence string
			CoveragePct                     *float64
		}
	}
	Interpretations []struct{ RuleID, Severity string }
	Freshness       struct{ DataAsOf *string }
}

func historyCardDataGet(t *testing.T, b *backend, target string, userID float64, username string) historyCardDataView {
	t.Helper()
	body := historyCardsBody(t, b, target, userID, username)
	var view historyCardDataView
	if err := json.Unmarshal([]byte(body), &view); err != nil {
		t.Fatalf("%v in %s", err, body)
	}
	return view
}

// values lists each series' point values by series id.
func (v historyCardDataView) values() map[string][]any {
	out := map[string][]any{}
	for _, series := range v.Series {
		values := []any{}
		for _, point := range series.Points {
			values = append(values, point["value"])
		}
		out[series.ID] = values
	}
	return out
}

func (v historyCardDataView) days() []string {
	var out []string
	if v.Calendar != nil {
		for _, day := range v.Calendar.Days {
			out = append(out, day.Date+" "+day.State)
		}
	}
	return out
}

func (v historyCardDataView) rules() []string {
	var out []string
	for _, item := range v.Interpretations {
		out = append(out, item.RuleID+" "+item.Severity)
	}
	return out
}

func (v historyCardDataView) asOf() string {
	if v.Freshness.DataAsOf == nil {
		return ""
	}
	return *v.Freshness.DataAsOf
}

func historyCardDataEqual(t *testing.T, what string, got, want any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%s = %#v, want %#v", what, got, want)
	}
}

func TestHistoryCardDataSoilRawLatestWinsProfilesAndCalendar(t *testing.T) {
	b, _ := newHistoryCardsBackend(t, "0",
		// A second row at one instant: the higher id wins.
		`INSERT INTO device_data(deveui,recorded_at,swt_1,swt_2) VALUES ('A840410000000001','2026-06-02T10:00:00.000Z',31,41)`)
	view := historyCardDataGet(t, b, historyCardDataZone+historyCardsSoil+"/data?aggregation=raw&"+historyCardDataJune, 1, "farmer")
	if view.CardType != "soil" || view.View != "soil-profile" || view.Timezone != "UTC" || view.Range.Label != "24h" {
		t.Fatalf("envelope = %+v", view)
	}
	historyCardDataEqual(t, "series", view.values(), map[string][]any{
		historyCardDataKiwi + ":swt_1": {5.0, 31.0},
		historyCardDataKiwi + ":swt_2": {5.0, 41.0},
	})
	first := view.Series[0]
	if first.Label != "Soil tension 1" || first.SourceLabel != "Row A" || first.SourceKey != "soil-src-d1506631a773" {
		t.Fatalf("series = %+v", first)
	}
	historyCardDataEqual(t, "point", first.Points[0], map[string]any{
		"t": "2026-06-01T10:00:00.000Z", "value": 5.0, "unit": "kPa", "dominantStatus": "wet_excess",
		"dominantStatusMethod": "soil-status-priority", "quality": "ok",
	})
	if view.Aggregation.Level != "raw" || view.Aggregation.Source != "device_data" || view.Aggregation.PointCount != 4 ||
		view.Aggregation.CoveragePct != nil || view.Aggregation.BucketSizeSeconds != nil ||
		view.Aggregation.CoverageConfidence != "unknown" || view.Aggregation.BucketAlignment != "request_anchored" {
		t.Fatalf("aggregation = %+v", view.Aggregation)
	}
	if len(view.Profiles) != 2 || view.Profiles[0].Value != 31 || view.Profiles[1].Value != 41 ||
		view.Profiles[1].Label != "Soil 2" || view.Profiles[1].Status != "optimal" {
		t.Fatalf("profiles = %+v", view.Profiles)
	}
	historyCardDataEqual(t, "days", view.days(), []string{"2026-06-01 wet_excess", "2026-06-02 optimal", "2026-06-03 no_data"})
	historyCardDataEqual(t, "rules", view.rules(), []string{"data-coverage-gap info"})
	historyCardDataEqual(t, "dataAsOf", view.asOf(), "2026-06-02T10:00:00.000Z")
}

func TestHistoryCardDataHourlyCoverage(t *testing.T) {
	b, _ := newHistoryCardsBackend(t, "0",
		`INSERT INTO device_data(deveui,recorded_at,swt_1,swt_2) VALUES
		('A840410000000001','2026-06-02T09:00:00.000Z',10,20),('A840410000000001','2026-06-02T09:30:00.000Z',12,22)`)
	view := historyCardDataGet(t, b, historyCardDataZone+historyCardsSoil+
		"/data?aggregation=hourly&from=2026-06-02T09:00:00.000Z&to=2026-06-02T12:00:00.000Z", 1, "farmer")
	historyCardDataEqual(t, "series", view.values(), map[string][]any{
		historyCardDataKiwi + ":swt_1": {12.0, 30.0, nil},
		historyCardDataKiwi + ":swt_2": {22.0, 40.0, nil},
	})
	var qualities []any
	for _, point := range view.Series[0].Points {
		qualities = append(qualities, point["quality"], point["coveragePct"], point["count"])
	}
	historyCardDataEqual(t, "buckets", qualities, []any{"ok", 100.0, 2.0, "partial", 50.0, 1.0, "gap", 0.0, 0.0})
	first := view.Series[0].Points[0]
	if first["bucketEnd"] != "2026-06-02T10:00:00.000Z" || first["min"] != 10.0 || first["max"] != 12.0 ||
		first["mean"] != 11.0 || first["median"] != 11.0 || first["latest"] != 12.0 {
		t.Fatalf("bucket = %v", first)
	}
	if view.Aggregation.CoveragePct == nil || *view.Aggregation.CoveragePct != 50 || view.Aggregation.CoverageConfidence != "derived" {
		t.Fatalf("aggregation = %+v", view.Aggregation)
	}
	historyCardDataEqual(t, "rules", view.rules(), []string{"data-coverage-gap warning"})
}

func TestHistoryCardDataEnvironmentSourcesAndFilter(t *testing.T) {
	b, _ := newHistoryCardsBackend(t, "0")
	target := historyCardDataZone + historyCardsEnvironment + "/data?aggregation=raw&" + historyCardDataJune
	view := historyCardDataGet(t, b, target, 1, "farmer")
	historyCardDataEqual(t, "series", view.values(), map[string][]any{
		historyCardDataKiwi + ":ambient_temperature": {20.0, 36.0},
		historyCardDataKiwi + ":relative_humidity":   {},
		historyCardDataKiwi + ":light_lux":           {},
		historyCardDataLSN50 + ":ext_temperature_c":  {},
		historyCardDataLSN50 + ":rain_mm_per_hour":   {},
	})
	historyCardDataEqual(t, "status", view.Series[0].Points[1]["dominantStatus"], "heat_stress")
	historyCardDataEqual(t, "days", view.days(), []string{"2026-06-01 normal", "2026-06-02 heat_stress", "2026-06-03 no_data"})

	filtered := historyCardDataGet(t, b, target+"&sourceKey=environment-src-b159117a9c08", 1, "farmer")
	historyCardDataEqual(t, "filtered", filtered.values(), map[string][]any{
		historyCardDataLSN50 + ":ext_temperature_c": {},
		historyCardDataLSN50 + ":rain_mm_per_hour":  {},
	})
	historyCardDataEqual(t, "filtered dataAsOf", filtered.asOf(), "2026-06-03T00:00:00.000Z")

	token := historySessionToken(t, 1, "farmer")
	historyCheck(t, historyRequest(b, http.MethodGet, target+"&source_key=environment-src-000000000000", token),
		400, `{"error":"Unknown history source"}`)
	historyCheck(t, historyRequest(b, http.MethodGet,
		historyCardDataZone+historyCardsDendro+"/data?sourceKey=dendro-src-b159117a9c08", token),
		400, `{"error":"Source filtering is only available for merged Soil and Environment cards"}`)
}

func TestHistoryCardDataDendroRecovery(t *testing.T) {
	b, _ := newHistoryCardsBackend(t, "0")
	view := historyCardDataGet(t, b, historyCardDataZone+historyCardsDendro+
		"/data?aggregation=raw&from=2026-06-02T00:00:00.000Z&to=2026-06-04T00:00:00.000Z", 1, "farmer")
	historyCardDataEqual(t, "series", view.values(), map[string][]any{
		historyCardDataLSN50 + ":dendro_stem_change_um": {},
		historyCardDataLSN50 + ":dendro_delta_mm":       {},
		historyCardDataLSN50 + ":dendro_ratio":          {0.4},
		historyCardDataLSN50 + ":dendro_position_mm":    {},
	})
	if view.Series[2].SourceLabel != "Dragino Lsn50" || len(view.Profiles) != 0 {
		t.Fatalf("view = %+v", view)
	}
	historyCardDataEqual(t, "days", view.days(), []string{"2026-06-02 no_data", "2026-06-03 incomplete_night_recovery"})
	historyCardDataEqual(t, "rules", view.rules(), []string{"data-coverage-gap info", "incomplete-night-recovery warning"})
}

func TestHistoryCardDataStoredSeason(t *testing.T) {
	b, _ := newHistoryCardsBackend(t, "0")
	target := historyCardDataZone + historyCardsSoil + "/data?range=season"
	view := historyCardDataGet(t, b, target, 1, "farmer")
	if view.Range.Label != "season" || view.Range.From != "2026-01-01T00:00:00.000Z" ||
		view.Range.To != "2026-12-31T23:59:59.999Z" || view.Range.SeasonName == nil || *view.Range.SeasonName != "Season" {
		t.Fatalf("range = %+v", view.Range)
	}
	if view.Aggregation.Level != "weekly" || view.Aggregation.Source != "device_data" {
		t.Fatalf("aggregation = %+v", view.Aggregation)
	}
	token := historySessionToken(t, 1, "farmer")
	historyCheck(t, historyRequest(b, http.MethodGet, historyCardDataGateway+"?range=season", token),
		400, `{"error":"Unsupported range"}`)
	historyRun(t, b, `UPDATE zone_seasons SET is_active=0 WHERE zone_id=1`)
	historyCheck(t, historyRequest(b, http.MethodGet, target, token),
		400, `{"error":"Season range is unavailable for this zone"}`)
}

func TestHistoryCardDataRollupsRecoverMissingBuckets(t *testing.T) {
	b, _ := newHistoryCardsBackend(t, "0", `INSERT INTO history_channel_rollups
		(zone_id,card_type,logical_source_key,channel_id,bucket_level,bucket_start,bucket_end,
		min_value,max_value,mean_value,median_value,latest_value,coverage_pct,coverage_confidence,sample_count,unit)
		VALUES (1,'soil','soil-src-d1506631a773','swt_1','daily','2026-06-01T00:00:00.000Z','2026-06-02T00:00:00.000Z',
		90,99,95,95,99,80,'derived',4,'kPa')`)
	view := historyCardDataGet(t, b, historyCardDataZone+historyCardsSoil+"/data?aggregation=daily&"+historyCardDataJune, 1, "farmer")
	historyCardDataEqual(t, "series", view.values(), map[string][]any{
		historyCardDataKiwi + ":swt_1": {99.0, 30.0, nil},
		historyCardDataKiwi + ":swt_2": {5.0, 40.0, nil},
	})
	// The one row left in swt_1's gap gives no cadence; swt_2's two rows do.
	// The buckets with a coverage are 80, 100, 100 and 0.
	if view.Aggregation.Source != "history_channel_rollups" || view.Aggregation.BucketAlignment != "zone_calendar" ||
		view.Aggregation.CoveragePct == nil || *view.Aggregation.CoveragePct != 70 ||
		view.Aggregation.CoverageConfidence != "unknown" {
		t.Fatalf("aggregation = %+v", view.Aggregation)
	}
	historyCardDataEqual(t, "days", view.days(), []string{"2026-06-01 dry_stress", "2026-06-02 optimal", "2026-06-03 no_data"})
}

func TestHistoryCardDataPointLimits(t *testing.T) {
	b, _ := newHistoryCardsBackend(t, "0",
		`WITH RECURSIVE n(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM n WHERE i<2000) INSERT INTO device_data(deveui,recorded_at,swt_1) SELECT 'A840410000000001',strftime('%Y-%m-%dT%H:%M:%fZ','2026-05-01','+'||i||' seconds'),10 FROM n`)
	for _, query := range []string{
		"range=30d&aggregation=15m",
		"aggregation=raw&from=2026-05-01T00:00:00.000Z&to=2026-05-02T00:00:00.000Z",
	} {
		view := historyCardDataGet(t, b, historyCardDataZone+historyCardsSoil+"/data?"+query, 1, "farmer")
		if view.Availability == nil || view.Availability.Available || view.Calendar != nil ||
			len(view.Interpretations) != 0 || len(view.Profiles) != 0 || view.Aggregation.PointCount != 0 {
			t.Fatalf("%s = %+v", query, view)
		}
		historyCardDataEqual(t, query+" reasons", view.Availability.Reasons,
			[]string{"point_budget_exceeded", "select_fewer_sources_or_coarser_aggregation"})
		historyCardDataEqual(t, query+" series", view.values(), map[string][]any{
			historyCardDataKiwi + ":swt_1": {},
			historyCardDataKiwi + ":swt_2": {},
		})
	}
}

func TestHistoryCardDataIrrigationEvents(t *testing.T) {
	b, _ := newHistoryCardsBackend(t, "0")
	view := historyCardDataGet(t, b, historyCardDataZone+historyCardsIrrigation+
		"/data?from=2026-06-01T00:00:00.000Z&to=2026-06-06T00:00:00.000Z", 1, "farmer")
	var events []string
	for _, event := range view.Events {
		events = append(events, event.T+" "+event.Label+" "+event.Severity)
	}
	historyCardDataEqual(t, "events", events, []string{
		"2026-06-01T00:00:00.000Z irrigate info",
		"2026-06-04T00:00:00.000Z skip info",
		"2026-06-05T00:00:00.000Z irrigate info",
	})
	if view.View != "event-timeline" || view.Availability != nil || len(view.Series) != 0 ||
		view.Aggregation.Level != "hourly" || view.Aggregation.PointCount != 3 || view.Limits.Truncated {
		t.Fatalf("view = %+v", view)
	}
	historyCardDataEqual(t, "days", view.days(), []string{
		"2026-06-01 irrigation_event", "2026-06-02 no_irrigation", "2026-06-03 no_irrigation",
		"2026-06-04 irrigation_event", "2026-06-05 irrigation_event",
	})
	historyCardDataEqual(t, "dataAsOf", view.asOf(), "2026-06-05T00:00:00.000Z")

	historyRun(t, b, `WITH RECURSIVE n(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM n WHERE i<200) INSERT INTO irrigation_events(user_id,irrigation_zone_id,action,created_at) SELECT 1,1,'irrigate',strftime('%Y-%m-%dT%H:%M:%fZ','2026-07-01','+'||i||' minutes') FROM n`)
	view = historyCardDataGet(t, b, historyCardDataZone+historyCardsIrrigation+
		"/data?from=2026-07-01T00:00:00.000Z&to=2026-07-02T00:00:00.000Z", 1, "farmer")
	if len(view.Events) != 200 || !view.Limits.Truncated {
		t.Fatalf("events = %d truncated = %v", len(view.Events), view.Limits.Truncated)
	}
}

func TestHistoryCardDataZoneCalendar(t *testing.T) {
	b, _ := newHistoryCardsBackend(t, "0", "UPDATE irrigation_zones SET timezone='Europe/Zurich' WHERE id=1")
	// Midnight to midnight spans 25 hours when Zurich returns to standard time.
	view := historyCardDataGet(t, b, historyCardDataZone+historyCardsIrrigation+
		"/data?from=2026-10-24T22:00:00.000Z&to=2026-10-25T23:00:00.000Z", 1, "farmer")
	historyCardDataEqual(t, "days", view.days(), []string{"2026-10-25 no_irrigation"})
}

func TestHistoryCardDataGatewayStatus(t *testing.T) {
	b, _ := newHistoryCardsBackend(t, "0")
	view := historyCardDataGet(t, b, historyCardDataGateway+
		"?from=2026-06-01T00:00:00.000Z&to=2026-06-05T00:00:00.000Z", 1, "farmer")
	if view.CardType != "gateway" || view.View != "status-overview" || len(view.Events) != 0 ||
		len(view.Series) != 0 || view.Aggregation.PointCount != 0 {
		t.Fatalf("view = %+v", view)
	}
	// Each owned device's latest uplink: the neighbour's and the removed
	// device's later ones are not read.
	historyCardDataEqual(t, "days", view.days(), []string{
		"2026-06-01 no_data", "2026-06-02 offline", "2026-06-03 offline", "2026-06-04 no_data",
	})
	historyCardDataEqual(t, "dataAsOf", view.asOf(), "2026-06-04T00:00:00.000Z")
}

func TestHistoryCardDataValidationAndAccess(t *testing.T) {
	b, _ := newHistoryCardsBackend(t, "0")
	soil := historyCardDataZone + historyCardsSoil + "/data"
	for _, example := range []struct {
		target   string
		userID   float64
		username string
		status   int
		body     string
	}{
		{soil + "?range=1y", 1, "farmer", 400, `{"error":"Unsupported range"}`},
		{soil + "?from=2026-06-01T00:00:00.000Z", 1, "farmer", 400, `{"error":"Both from and to are required when using an explicit range"}`},
		{soil + "?from=bad&to=worse", 1, "farmer", 400, `{"error":"Invalid from/to range"}`},
		{soil + "?range=custom", 1, "farmer", 400, `{"error":"Custom range requires from and to"}`},
		{soil + "?range=season&" + historyCardDataJune, 1, "farmer", 400, `{"error":"Season range uses zone season boundaries; use custom for explicit from/to"}`},
		{soil + "?view=status-overview", 1, "farmer", 400, `{"error":"Unsupported view"}`},
		{soil + "?aggregation=monthly", 1, "farmer", 400, `{"error":"Unsupported aggregation"}`},
		{"/api/history/zones/abc/cards/x/data", 1, "farmer", 400, `{"error":"Invalid zone ID"}`},
		{"/api/history/zones/3/cards/" + historyCardsSoil + "/data", 1, "farmer", 404, `{"error":"Zone not found or access denied"}`},
		{soil, 2, "second", 404, `{"error":"Zone not found or access denied"}`},
		{historyCardDataZone + "zone-one:soil:other/data", 1, "farmer", 404, `{"error":"History card not found"}`},
		{"/api/history/zones/999/cards/x/data?view=advanced", 1, "farmer", 404, `{"error":"Not found"}`},
		{"/api/history/gateways/nope/cards/x/data", 1, "farmer", 400, `{"error":"Invalid gateway EUI"}`},
		{"/api/history/gateways/0016C001F1000002/cards/x/data", 1, "farmer", 404, `{"error":"Gateway not found or access denied"}`},
	} {
		historyCheck(t, historyRequest(b, http.MethodGet, example.target, historySessionToken(t, example.userID, example.username)),
			example.status, example.body)
	}
	historyCheck(t, historyRequest(b, http.MethodGet, soil, ""), 401, historyErrorUnauthorized)
	historyCheck(t, historyRequest(b, http.MethodGet, soil, "Bearer forged"), 401, historyErrorInvalidToken)
}

func TestHistoryCardDataScopedAccess(t *testing.T) {
	b, _ := newHistoryCardsBackend(t, "1")
	// Zone history is account-wide: both owners' devices are sources.
	view := historyCardDataGet(t, b, historyCardDataZone+historyCardsSoil+
		"/data?aggregation=raw&from=2026-06-01T00:00:00.000Z&to=2026-06-11T00:00:00.000Z", 2, "second")
	var sources []string
	for _, series := range view.Series {
		sources = append(sources, series.SourceLabel)
	}
	historyCardDataEqual(t, "sources", slices.Compact(sources), []string{"Row A", "Neighbour"})
	historyCardDataEqual(t, "rules", view.rules(), []string{"root-zone-dry warning", "data-coverage-gap info"})

	historyCheck(t, historyRequest(b, http.MethodGet, historyCardDataGateway, historySessionToken(t, 1, "farmer")),
		403, `{"error":"insufficient role"}`)
	historyCheck(t, historyRequest(b, http.MethodGet, historyCardDataGateway, historySessionToken(t, 1, "ghost")),
		403, historyErrorForbidden)
	historyCardDataGet(t, b, historyCardDataGateway, 3, "boss")
}

func TestHistoryCardDataIsReadOnly(t *testing.T) {
	for _, mode := range []struct {
		scoped string
		userID float64
		admin  string
	}{{"0", 1, "farmer"}, {"1", 3, "boss"}} {
		b, path := newHistoryCardsBackend(t, mode.scoped)
		before := historyCardsFiles(t, path)
		for _, card := range []string{historyCardsSoil, historyCardsDendro, historyCardsEnvironment, historyCardsIrrigation} {
			for _, query := range []string{"", "?range=30d", "?range=season", "?aggregation=weekly"} {
				historyCardDataGet(t, b, historyCardDataZone+card+"/data"+query, 1, "farmer")
			}
		}
		historyCardDataGet(t, b, historyCardDataGateway, mode.userID, mode.admin)
		if !bytes.Equal(before, historyCardsFiles(t, path)) {
			t.Fatalf("scoped %s: a card data request changed the database", mode.scoped)
		}
	}
}
